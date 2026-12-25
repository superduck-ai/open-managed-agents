//go:build integration

package channels

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/jackc/pgx/v5"
	"github.com/superduck-ai/open-managed-agents/internal/channels/contracts"
	"github.com/superduck-ai/open-managed-agents/internal/codesessions"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/identities"
	"github.com/superduck-ai/open-managed-agents/internal/vaults"
)

type orderedPairingIngress struct {
	autoPairingIngress
	store *db.DB
	owner string
}

func (i orderedPairingIngress) PrepareSelfPairing(ctx context.Context, in identities.Ingress) (db.ScopePairingRecord, error) {
	return i.store.FindScopePairing(ctx, in.WorkspaceUUID, "pair")
}

func (i orderedPairingIngress) PersonalActorIdentity(context.Context, identities.Ingress, bool) (db.IdentityRecord, error) {
	return db.IdentityRecord{UUID: i.owner, Enabled: true}, nil
}

func (i orderedPairingIngress) ConfirmSelfPairing(ctx context.Context, in identities.Ingress, id string, _ *int) error {
	return i.store.ActivateScopePairingByID(ctx, db.ActivateScopePairingParams{
		WorkspaceUUID: in.WorkspaceUUID, ExternalID: id, IdentityUUID: i.owner, AgentExternalID: in.AgentExternalID, ResumeOAuth: in.ResumeOAuth,
	})
}

type orderedPairingAdapter struct {
	groupCardAdapter
	onOpen  func()
	inputID string
	keys    []string
	queued  []channelMessage
}

func (*orderedPairingAdapter) OAuthProvider() vaults.EnvOAuthProviderSnapshot {
	return testPairingProvider("custom:identity", "identity")
}

func (*orderedPairingAdapter) OAuthUserID(_ context.Context, token string) (string, error) {
	return token, nil
}

func (a *orderedPairingAdapter) OpenReply(ctx context.Context, msg *channelMessage, initial ...contracts.Reply) (channelReplyStream, error) {
	if a.onOpen != nil {
		a.onOpen()
	}
	a.inputID = initial[0].Interactions[0].Value.SourceID
	a.keys = append(a.keys, initial[0].DeliveryKey)
	return a.groupCardAdapter.OpenReply(ctx, msg, initial...)
}

func (a *orderedPairingAdapter) QueueInput(_ context.Context, msg *channelMessage) error {
	a.queued = append(a.queued, *msg)
	return nil
}

func pairingDatabase(t *testing.T) (*db.DB, *pgx.Conn) {
	t.Helper()
	address := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if address == "" {
		t.Skip("需要隔离 PostgreSQL")
	}
	ctx := t.Context()
	conn, err := pgx.Connect(ctx, address)
	if err != nil {
		t.Fatal(err)
	}
	schema := "channel_pairing_" + strings.ReplaceAll(uuid.NewV4().String(), "-", "")
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
	if _, err = conn.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = conn.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	if _, err = conn.Exec(ctx, "SET search_path TO "+schema); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	store, err := db.Open(ctx, config.Config{Database: config.DatabaseConfig{URL: u.String()}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	if err = store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	return store, conn
}

func orderedPairingWorker(t *testing.T) (*Service, *channelWorker, *orderedPairingAdapter, *pgx.Conn) {
	t.Helper()
	store, conn := pairingDatabase(t)
	ctx := t.Context()
	org, workspace, channel := uuid.NewV4().String(), uuid.NewV4().String(), uuid.NewV4().String()
	const mounts = `{"personal_oauth_providers":[{"provider":"custom:docs","trigger":"pairing"},{"provider":"custom:later","trigger":"on_demand"},{"provider":"custom:existing","trigger":"pairing"},{"provider":"custom:calendar","trigger":"pairing"}]}`
	_, err := conn.Exec(ctx, `INSERT INTO workspaces(uuid,external_id,organization_uuid,name) VALUES($1,'ws_test',$2,'测试')`, workspace, org)
	if err != nil {
		t.Fatal(err)
	}
	_, err = conn.Exec(ctx, `INSERT INTO channels(uuid,external_id,organization_uuid,workspace_uuid,agent_external_id,name,channel_type,mode,binding_status,app_id,identity_resolution_mode,mounts)
		VALUES($1,'chnl_multi',$2,$3,'agent_test','首次授权','feishu','pairing','bound','app_test','pairing',$4)`, channel, org, workspace, mounts)
	if err != nil {
		t.Fatal(err)
	}
	_, err = conn.Exec(ctx, `INSERT INTO channel_pairings(external_id,organization_uuid,workspace_uuid,channel_uuid,channel_external_id,scope_kind,platform_account,remote_id)
		VALUES('pair',$1,$2,$3,'chnl_multi','direct','app_test','alice')`, org, workspace, channel)
	if err != nil {
		t.Fatal(err)
	}
	w, _ := testWorker(t, &fakeRuntimeStore{}, "")
	w.record, err = store.GetChannelRecordByID(ctx, org, workspace, "chnl_multi")
	if err != nil {
		t.Fatal(err)
	}
	adapter := &orderedPairingAdapter{}
	w.adapter = adapter
	w.supervisor.store = store
	w.supervisor.ingress = orderedPairingIngress{store: store, owner: uuid.NewV4().String()}
	w.supervisor.workers[w.record.ExternalID] = w
	w.supervisor.oauthOrigin = "https://console.example.com"
	w.supervisor.cipher = testCipher(t)
	s := &Service{store: store, supervisor: w.supervisor}
	s.WithOAuthProviders(personalOAuthDirectory{
		testPairingProvider("custom:docs", "docs"),
		testPairingProvider("custom:existing", "existing"),
		testPairingProvider("custom:calendar", "calendar"),
	}, func(context.Context, db.VaultCredential) error { return nil }, nil)
	return s, w, adapter, conn
}

func savePairingCredential(t *testing.T, s *Service, ch db.ChannelRecord, name, flowID string) string {
	t.Helper()
	ctx := t.Context()
	vaultID, err := s.ensurePersonalVault(ctx, ch, "alice")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	key := strings.ToUpper(name) + "_TOKEN"
	if name == "later" {
		key = "LARKSUITE_CLI_USER_ACCESS_TOKEN"
	}
	cred := db.VaultCredential{
		UUID: uuid.NewV4().String(), ExternalID: "vcrd_" + name, OrganizationUUID: ch.OrganizationUUID, WorkspaceUUID: ch.WorkspaceUUID,
		VaultExternalID: vaultID, DisplayName: name, AuthType: "env_oauth", CredentialKey: key, Metadata: json.RawMessage(`{}`), CreatedAt: now, UpdatedAt: now,
		Auth:          json.RawMessage(fmt.Sprintf(`{"type":"env_oauth","provider":"custom:%s","secret_name":"%s","placeholder":"oma_ph_example","networking":{"type":"unrestricted"}}`, name, key)),
		SecretPayload: json.RawMessage(`{"type":"env_oauth","access_token":"synthetic-token"}`),
	}
	if err := vaults.SealCredentialSecret(ctx, s.supervisor.cipher, &cred); err != nil {
		t.Fatal(err)
	}
	if flowID == "" {
		_, err = s.store.CreateVaultCredential(ctx, cred)
	} else {
		_, err = s.store.SaveEnvOAuthCredential(ctx, flowID, cred, false)
	}
	if err != nil {
		t.Fatal(err)
	}
	return cred.ExternalID
}

func claimPairingFlow(t *testing.T, store *db.DB, link string) db.EnvOAuthFlow {
	t.Helper()
	u, err := url.Parse(link)
	if err != nil {
		t.Fatal(err)
	}
	id := u.Query().Get("state")
	if ok, err := store.ClaimEnvOAuthFlow(t.Context(), id, time.Now().UTC()); err != nil || !ok {
		t.Fatalf("无法认领授权 %v", err)
	}
	flow, err := store.GetEnvOAuthFlow(t.Context(), id)
	if err != nil || flow.Continuation == nil {
		t.Fatalf("无法读取授权目标 %v", err)
	}
	return flow
}

func TestOrderedPairingOAuthPostgres(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		steps      []string
	}{
		{"等待第二项时首项凭据被删除", "p2p", []string{"docs", "calendar", "docs"}},
		{"p2p", "p2p", []string{"docs", "calendar"}},
		{"group", "group", []string{"docs", "calendar"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, w, a, _ := orderedPairingWorker(t)
			ch := w.record
			savePairingCredential(t, s, ch, "existing", "")
			msg := &channelMessage{MessageID: "first", ChatID: "room", ChatType: tc.kind, UserID: "alice", RootID: "topic", Content: "原消息"}
			if err := w.receiveChannelMessage(ctx, msg); err != nil {
				t.Fatal(err)
			}
			var c *db.OAuthContinuation
			for index, name := range tc.steps {
				w.restoreInputs(ctx)
				if len(a.queued) != 0 || a.opens != index+1 || a.recipient.UserID != "alice" || a.recipient.ChatType != "p2p" || !strings.Contains(a.card, "provider=custom%3A"+name) {
					t.Fatalf("第 %d 步发卡或消息状态错误 %d %d %s", index+1, a.opens, len(a.queued), a.card)
				}
				pair, err := s.store.FindScopePairing(ctx, ch.WorkspaceUUID, "pair")
				if err != nil || pair.Status != "pending" {
					t.Fatalf("提前激活 %s %v", pair.Status, err)
				}
				if index > 0 {
					if _, err := s.OAuthContinuationTarget(ctx, ch.WorkspaceUUID, c); !errors.Is(err, db.ErrInvalidState) {
						t.Fatalf("旧卡仍有效 %v", err)
					}
				}
				if index == 1 && len(tc.steps) == 3 {
					vaultID, err := s.ensurePersonalVault(ctx, ch, "alice")
					if err != nil {
						t.Fatal(err)
					}
					if err = s.store.DeleteVaultCredential(ctx, ch.WorkspaceUUID, vaultID, "vcrd_docs"); err != nil {
						t.Fatal(err)
					}
				}
				key := "custom:" + name
				link, err := s.BeginPairingOAuth(ctx, ch.ExternalID, a.inputID, key, "browser")
				if err != nil {
					t.Fatal(err)
				}
				identity := claimPairingFlow(t, s.store, link)
				if _, err := s.CompleteOAuthIdentity(ctx, identity, "bob"); err == nil {
					t.Fatal("其他发送者通过身份核验")
				}
				link, err = s.CompleteOAuthIdentity(ctx, identity, "alice")
				if err != nil {
					t.Fatal(err)
				}
				flow := claimPairingFlow(t, s.store, link)
				c = flow.Continuation
				if flow.ProviderKey != key || c.PairingProvider != key || c.Identity {
					t.Fatalf("错误的授权目标 %s", flow.ProviderKey)
				}
				id := savePairingCredential(t, s, ch, name, flow.ExternalID)
				if err := s.CompletePairingOAuth(ctx, ch.WorkspaceUUID, c, id); err != nil {
					t.Fatal(err)
				}
			}
			w.restoreInputs(ctx)
			if err := s.CompletePairingOAuth(ctx, ch.WorkspaceUUID, c, "vcrd_"+tc.steps[len(tc.steps)-1]); err != nil {
				t.Fatal(err)
			}
			if err := w.receiveChannelMessage(ctx, msg); err != nil {
				t.Fatal(err)
			}
			w.restoreInputs(ctx)
			pair, err := s.store.FindScopePairing(ctx, ch.WorkspaceUUID, "pair")
			if err != nil || pair.Status != "active" {
				t.Fatalf("授权完成后配对未激活 %v", err)
			}
			seen := make(map[string]bool)
			for _, key := range a.keys {
				if seen[key] || key == "" {
					t.Fatalf("投递键为空或重复: %v", a.keys)
				}
				seen[key] = true
			}
			if len(a.keys) != len(tc.steps) || len(a.queued) != 1 || a.queued[0].Content != msg.Content || a.queued[0].RootID != msg.RootID || a.queued[0].MessageID != msg.MessageID || a.queued[0].ChatID != msg.ChatID {
				t.Fatalf("未按顺序授权或原消息重复投递 %v %+v", a.keys, a.queued)
			}
		})
	}
}

func TestNextTurnOAuthPostgres(t *testing.T) {
	ctx := t.Context()
	s, w, a, conn := orderedPairingWorker(t)
	ch := w.record
	provider := testPairingProvider("custom:later", "later")
	provider.DefaultSecretName = "LARKSUITE_CLI_USER_ACCESS_TOKEN"
	s.WithOAuthProviders(personalOAuthDirectory{provider}, s.prepareEnvOAuth, nil)
	vault, err := s.ensurePersonalVault(ctx, ch, "alice")
	if err != nil {
		t.Fatal(err)
	}
	org, ws := ch.OrganizationUUID, ch.WorkspaceUUID
	const scopeKey = "chat:room"
	const sessionID = "sesn_next"
	sid := uuid.NewV4().String()
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := conn.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO sessions (uuid,external_id,agent_uuid,organization_uuid,workspace_uuid,environment_uuid,agent_version,agent_snapshot,environment_external_id,agent_external_id,metadata,vault_ids) VALUES ($1,'sesn_next',gen_random_uuid(),$2,$3,gen_random_uuid(),1,'{}','env_test','agent_test',jsonb_build_object('app_id','app_test','channel_id','chnl_multi','actor_id','alice','chat_type','p2p','scope_id','chat:room','oauth_vault_id',$4::text),jsonb_build_array($4::text))`, sid, org, ws, vault)
	exec(`INSERT INTO session_events(external_id,organization_uuid,workspace_uuid,session_uuid,session_external_id,event_type,payload) VALUES ('evt_msg',$1,$2,$3,'sesn_next','user.message','{}')`, org, ws, sid)
	exec(`INSERT INTO channel_inputs(organization_uuid,workspace_uuid,channel_uuid,channel_type,account_id,message_id,scope_key,payload,state,session_external_id,input_event_id) VALUES ($1,$2,$3,'feishu','app_test','first','chat:room','{"chat_type":"p2p","user_id":"alice","message_id":"first","chat_id":"room"}','handed_off','sesn_next','evt_msg')`, org, ws, ch.UUID)
	if err = s.store.SetChannelSessionBinding(ctx, ch.ExternalID, scopeKey, sessionID, "", 0); err != nil {
		t.Fatal(err)
	}
	code := db.CodeSession{WorkspaceUUID: ws, OrganizationUUID: org, SessionExternalID: sessionID}
	req := codesessions.OAuthRequest{Provider: "custom:removed", TargetHost: "open.feishu.cn", SecretName: provider.DefaultSecretName, Reason: "missing", Kind: "env_oauth", NextTurn: true}
	if err = s.QueueOAuthTurn(ctx, code, req); !errors.Is(err, errOAuthProviderNotAllowed) {
		t.Fatalf("unlisted: %v", err)
	}
	req.Provider = provider.ProviderKey
	exec(`UPDATE channels SET enabled=false WHERE uuid=$1`, ch.UUID)
	if err := s.store.EnqueueChannelOAuthTurn(ctx, w.inputScope(), db.ChannelInput{MessageID: "oauth:disabled", ScopeKey: scopeKey, Payload: `{"oauth_turn":{}}`}); !errors.Is(err, db.ErrInvalidState) {
		t.Fatalf("disabled channel reported a pending turn: %v", err)
	}
	exec(`UPDATE channels SET enabled=true WHERE uuid=$1`, ch.UUID)
	for range 2 {
		if err = s.QueueOAuthTurn(ctx, code, req); err != nil {
			t.Fatal(err)
		}
	}
	w.restoreInputs(ctx)
	if a.opens != 1 || a.recipient.UserID != "alice" || len(a.queued) != 0 {
		t.Fatalf("unexpected delivery: %d", a.opens)
	}
	link, err := s.BeginPairingOAuth(ctx, ch.ExternalID, a.inputID, req.Provider, "browser")
	if err != nil {
		t.Fatal(err)
	}
	identity := claimPairingFlow(t, s.store, link)
	if _, err = s.CompleteOAuthIdentity(ctx, identity, "bob"); err == nil {
		t.Fatal("cross-user grant")
	}
	link, err = s.CompleteOAuthIdentity(ctx, identity, "alice")
	if err != nil {
		t.Fatal(err)
	}
	flow := claimPairingFlow(t, s.store, link)
	credID := savePairingCredential(t, s, ch, "later", flow.ExternalID)
	w.ctx, w.cancel = context.WithCancel(ctx)
	defer w.cancel()
	w.enqueueScope(scopeKey)
	for range 2 {
		if err = s.CompletePairingOAuth(ctx, ws, flow.Continuation, credID); err != nil {
			t.Fatal(err)
		}
	}
	row, err := s.store.PairingOAuthInput(ctx, w.inputScope(), a.inputID)
	if err != nil || row.State != "prepared" || !strings.Contains(row.Payload, continueCLIMessage) {
		t.Fatalf("resume: %s %v", row.State, err)
	}
	w.mu.Lock()
	count := len(w.scopes[scopeKey].queue)
	w.mu.Unlock()
	if count != 1 {
		t.Fatalf("duplicate callback enqueued %d turns", count)
	}
	var msg channelMessage
	if err = json.Unmarshal([]byte(row.Payload), &msg); err != nil {
		t.Fatal(err)
	}
	msg.Input = &row
	if id, err := w.inputSession(ctx, &msg, scopeKey); err != nil || id != sessionID {
		t.Fatalf("unexpected resume session: %s %v", id, err)
	}
	if err = s.store.SetChannelSessionBinding(ctx, ch.ExternalID, scopeKey, "sesn_other", "", 0); err != nil {
		t.Fatal(err)
	}
	if _, err = w.inputSession(ctx, &msg, scopeKey); !errors.Is(err, errChannelExecutionHeld) {
		t.Fatalf("stale session: %v", err)
	}
	if err = s.store.SetChannelSessionBinding(ctx, ch.ExternalID, scopeKey, sessionID, "", 0); err != nil {
		t.Fatal(err)
	}
	exec(`INSERT INTO session_events(external_id,organization_uuid,workspace_uuid,session_uuid,session_external_id,event_type,payload) VALUES ('evt_stop',$1,$2,$3,'sesn_next','user.interrupt','{}')`, org, ws, sid)
	if _, err = w.inputSession(ctx, &msg, scopeKey); !errors.Is(err, errChannelExecutionHeld) {
		t.Fatalf("stopped: %v", err)
	}
}

func TestPendingPairingOAuthPostgres(t *testing.T) {
	ctx := t.Context()
	s, w, a, _ := orderedPairingWorker(t)
	savePairingCredential(t, s, w.record, "existing", "")
	a.onOpen = func() {
		a.onOpen = nil
		savePairingCredential(t, s, w.record, "docs", "")
	}
	msg := &channelMessage{MessageID: "concurrent", ChatID: "room", ChatType: "p2p", UserID: "alice", Content: "原消息"}
	if err := w.receiveChannelMessage(ctx, msg); err != nil {
		t.Fatal(err)
	}
	w.restoreInputs(ctx)
	w.restoreInputs(ctx)
	if a.opens != 2 || len(a.queued) != 0 || !strings.Contains(a.card, "provider=custom%3Acalendar") {
		t.Fatalf("首次授权在发卡时完成，未进入下一项授权: opens=%d queued=%d", a.opens, len(a.queued))
	}
	row, err := s.store.PairingOAuthInput(ctx, w.inputScope(), a.inputID)
	if err != nil || row.State != "pairing_wait" || !strings.Contains(row.Payload, "custom:calendar") {
		t.Fatalf("下一项授权未正确等待: %s %v", row.State, err)
	}
}
