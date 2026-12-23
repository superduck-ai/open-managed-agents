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

type orderedPairingDirectory struct{}

func (orderedPairingDirectory) ResolveEnvOAuthProvider(_ context.Context, key string) (vaults.EnvOAuthProviderSnapshot, error) {
	name := strings.TrimPrefix(key, "custom:")
	return testPairingProvider(key, name), nil
}

func testPairingProvider(key, name string) vaults.EnvOAuthProviderSnapshot {
	return vaults.EnvOAuthProviderSnapshot{
		ProviderKey: key, Name: name, Version: 1, DefaultSecretName: strings.ToUpper(name) + "_TOKEN", NetworkingType: "unrestricted", Enabled: true, Configured: true,
		AuthorizeEndpoint: "https://example.com/authorize", TokenEndpoint: "https://example.com/token", ClientID: name, TokenEndpointAuthMethod: "client_secret_post", TokenEndpointEncoding: "json",
	}
}

type orderedPairingAdapter struct {
	groupCardAdapter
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

func orderedPairingWorker(t *testing.T) (*Service, *channelWorker, *orderedPairingAdapter) {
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
	s.WithOAuthProviders(orderedPairingDirectory{}, nil)
	return s, w, adapter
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
	for _, kind := range []string{"p2p", "group"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			s, w, a := orderedPairingWorker(t)
			ch := w.record
			savePairingCredential(t, s, ch, "existing", "")
			msg := &channelMessage{MessageID: "first", ChatID: "room", ChatType: kind, UserID: "alice", RootID: "topic", Content: "原消息"}
			if err := w.receiveChannelMessage(ctx, msg); err != nil {
				t.Fatal(err)
			}
			var c *db.OAuthContinuation
			for index, name := range []string{"docs", "calendar"} {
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
			if err := s.CompletePairingOAuth(ctx, ch.WorkspaceUUID, c, "vcrd_calendar"); err != nil {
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
			if len(a.keys) != 2 || a.keys[0] == a.keys[1] || len(a.queued) != 1 || a.queued[0].Content != msg.Content || a.queued[0].RootID != msg.RootID || a.queued[0].MessageID != msg.MessageID || a.queued[0].ChatID != msg.ChatID {
				t.Fatalf("未按顺序授权或原消息重复投递 %v %+v", a.keys, a.queued)
			}
		})
	}
}
