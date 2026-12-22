package identities

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func TestPersonalPairingInheritsCurrentChannelVersion(t *testing.T) {
	store := &selfPairingStore{
		acceptanceStore: newAcceptanceStore(),
		pairings:        map[string]db.ScopePairingRecord{}, links: map[string]string{}, version: new(4),
	}
	service := NewService(store, nil)
	in := Ingress{
		OrganizationUUID: "org", WorkspaceUUID: "ws", ChannelUUID: "channel", ChannelExternalID: "chn_self",
		ChannelType: "feishu", AppID: "app", ChatType: "p2p", ActorID: "ou_left", DisplayName: "张三", AgentExternalID: "agent_catalog",
	}
	first, err := service.Resolve(t.Context(), in)
	if err != nil || first.Mode != "execute" || first.AgentVersion != 4 || store.pairings[first.PairingExternalID].AgentVersion != nil {
		t.Fatalf("自动配对应动态继承渠道版本：%+v %v", first, err)
	}
	for _, v := range []*int{new(7), nil} {
		store.version = v
		preview, previewErr := service.Preview(t.Context(), in)
		actual, resolveErr := service.Resolve(t.Context(), in)
		if previewErr != nil || resolveErr != nil || preview.Mode != "execute" || actual.Mode != "execute" ||
			preview.AgentVersion != versionValue(v) || actual.AgentVersion != preview.AgentVersion || actual.PairingExternalID != first.PairingExternalID {
			t.Fatalf("更改版本后预览与执行不符：%+v %+v %v %v", preview, actual, previewErr, resolveErr)
		}
	}
	store.version = new(8)
	in.AgentExternalID = "agent_other"
	if d, err := service.Resolve(t.Context(), in); err != nil || d.AgentExternalID != "agent_catalog" || d.AgentVersion != 0 {
		t.Fatalf("其他智能体的版本不应套用到已有配对：%+v %v", d, err)
	}
}

func TestPatchPairingVersion(t *testing.T) {
	dbStore := newAcceptanceStore()
	row := dbStore.pairings["ou_alice"]
	row.AgentVersion, row.ChannelUUID, row.PlatformAccount = new(4), "channel", "app"
	store := &selfPairingStore{acceptanceStore: dbStore, pairings: map[string]db.ScopePairingRecord{row.ExternalID: row}, version: new(7)}
	service := NewService(store, nil)
	router := chi.NewRouter()
	NewHandler(service, slog.Default()).RegisterConsole(router)
	in := Ingress{WorkspaceUUID: "ws", ChannelUUID: "channel", AppID: "app", ActorID: row.RemoteID, AgentExternalID: row.AgentExternalID, ChatType: "p2p"}
	for _, tc := range []struct {
		body         string
		status, want int
		revision     int64
	}{
		{`{"revision":1,"agent_id":"agent_catalog"}`, 200, 4, 1},
		{`{"revision":1,"agent_version":0}`, 400, 4, 1},
		{`{"revision":1,"agent_version":null}`, 200, 7, 2},
		{`{"revision":2,"agent_version":null}`, 200, 7, 2},
		{`{"revision":1,"agent_version":5}`, 409, 7, 2},
		{`{"revision":2,"agent_version":5}`, 200, 5, 3},
	} {
		ctx := auth.WithPrincipal(t.Context(), auth.Principal{OrganizationUUID: "org", WorkspaceUUID: "ws"})
		req := httptest.NewRequestWithContext(ctx, http.MethodPatch, "/workspaces/ws/channel_pairings/"+row.ExternalID, strings.NewReader(tc.body))
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		d, err := service.Preview(ctx, in)
		if resp.Code != tc.status || err != nil || d.AgentVersion != tc.want || d.BindingRevision != tc.revision || d.IdentityUUID != *row.IdentityUUID {
			t.Fatalf("%s: %d %s %+v %v", tc.body, resp.Code, resp.Body, d, err)
		}
	}
}

func (s *selfPairingStore) RebindScopePairing(_ context.Context, p db.RebindScopePairingParams) error {
	row := s.pairings[p.ExternalID]
	row.AgentVersion, row.AgentExternalID, row.IdentityUUID = p.AgentVersion, p.AgentExternalID, &p.IdentityUUID
	row.Revision++
	s.pairings[p.ExternalID] = row
	return nil
}

func TestSelfPairingUsesActorIdentityAndKeepsOriginalTarget(t *testing.T) {
	store := &selfPairingStore{
		acceptanceStore: newAcceptanceStore(),
		pairings:        map[string]db.ScopePairingRecord{},
		version:         new(4),
		links:           map[string]string{},
	}
	service := NewService(store, nil)
	ingress := Ingress{
		OrganizationUUID: "org", WorkspaceUUID: "ws", ChannelUUID: "channel", ChannelExternalID: "chn_self",
		ChannelType: "feishu", AppID: "app", ChatType: "p2p", ActorID: "ou_left", DisplayName: "张三",
		AgentExternalID: "agent_catalog",
	}
	preview, err := service.Preview(t.Context(), ingress)
	if err != nil || preview.Mode != "hold" || len(store.pairings) != 0 || len(store.links) != 0 {
		t.Fatalf("预览创建了配对或身份：%+v %v", preview, err)
	}
	prepared, err := service.PrepareSelfPairing(t.Context(), ingress)
	pending := prepared.ExternalID
	if err != nil || pending == "" || store.pairings[pending].Status != "pending" || len(store.links) != 0 {
		t.Fatalf("授权前应仅保存待配对记录：%q %v", pending, err)
	}
	if err := service.ConfirmSelfPairing(t.Context(), ingress, pending, store.version); err != nil {
		t.Fatal(err)
	}
	if again, err := service.PrepareSelfPairing(t.Context(), ingress); err != nil || again.Status != "active" || again.ExternalID != pending {
		t.Fatalf("未找到已有配对：%+v %v", again, err)
	}
	owner, err := service.PersonalActorIdentity(t.Context(), ingress, true)
	if err != nil {
		t.Fatal(err)
	}
	decision, err := service.Resolve(t.Context(), ingress)
	if err != nil || decision.Mode != "execute" || decision.IdentityUUID != owner.UUID || decision.AgentVersion != 4 {
		t.Fatalf("首条私聊没有使用已有个人身份和固定版本执行：%+v %v", decision, err)
	}
	left, err := store.FindOpenScopePairing(t.Context(), ingress.ChannelUUID, "direct", ingress.AppID, ingress.ActorID)
	if err != nil {
		t.Fatal(err)
	}
	first := left.ExternalID
	ingress.AgentExternalID = "agent_new"
	store.version = nil
	again, err := service.Resolve(t.Context(), ingress)
	if err != nil || again.AgentExternalID != "agent_catalog" || again.AgentVersion != 4 {
		t.Fatalf("已有配对目标被覆盖：%+v %v", again, err)
	}
	other := ingress
	other.ActorID, other.DisplayName = "ou_right", "李四"
	if err := service.ConfirmSelfPairing(t.Context(), other, first, nil); err == nil {
		t.Fatal("其他用户能操作旧确认卡片")
	}
	principal := auth.Principal{OrganizationUUID: "org", WorkspaceUUID: "ws"}
	if _, err := service.UpdatePairing(t.Context(), principal, first, PairingWrite{IdentityID: "idn_right", Revision: 1}); err == nil {
		t.Fatal("管理操作把个人配对改到了另一个身份")
	}
	if _, err := service.UpdateIdentity(t.Context(), principal, owner.ExternalID, IdentityInput{SubjectID: "ou_other"}); err == nil {
		t.Fatal("普通身份编辑可以更换个人身份的归属")
	}
	if err := service.DeleteIdentity(t.Context(), principal, owner.ExternalID); err == nil {
		t.Fatal("普通删除可以清除个人身份的稳定归属")
	}
	current, err := store.FindScopePairing(t.Context(), "ws", first)
	if err != nil || current.AgentExternalID != "agent_catalog" || current.AgentVersion == nil || *current.AgentVersion != 4 || current.Revision != 1 {
		t.Fatalf("重复确认覆盖了已有配对: %+v %v", current, err)
	}
	second, err := service.Resolve(t.Context(), other)
	if err != nil || second.Mode != "execute" || second.IdentityUUID == owner.UUID {
		t.Fatalf("不同操作者没有创建独立身份：%+v %v", second, err)
	}
	left.Status = "unbound"
	store.pairings[first] = left
	if err := service.ConfirmSelfPairing(t.Context(), ingress, first, nil); err == nil {
		t.Fatal("旧卡片恢复了已解绑配对")
	}
	disabled := store.identities[owner.UUID]
	disabled.Enabled = false
	store.identities[owner.UUID] = disabled
	held, err := service.Resolve(t.Context(), ingress)
	if err != nil || held.Mode != "hold" {
		t.Fatalf("自动配对绕过身份停用：%+v %v", held, err)
	}
	disabled.Enabled = true
	store.identities[owner.UUID] = disabled
	rebound, err := service.Resolve(t.Context(), ingress)
	if err != nil || rebound.Mode != "execute" || rebound.IdentityUUID != owner.UUID || rebound.AgentExternalID != "agent_new" {
		t.Fatalf("重新配对应复用身份并使用当前执行目标：%+v %v", rebound, err)
	}
}

func TestLegacyChannelKeepsAdmissionAndOnlyResumesMatchingConfirmedInput(t *testing.T) {
	store := newAcceptanceStore()
	service := NewService(store, nil)
	ingress := Ingress{
		OrganizationUUID: "org", WorkspaceUUID: "ws", ChannelUUID: "channel", ChannelExternalID: "chn_legacy",
		ChannelType: "feishu", ChannelMode: "pairing", ChatType: "p2p", AppID: "app", ActorID: "ou_alice",
	}
	allow, err := service.AllowsSelfPairing(t.Context(), ingress)
	if err != nil || allow {
		t.Fatalf("旧准入模式启用了新自助配对：%v %v", allow, err)
	}
	decision, err := service.Resolve(t.Context(), ingress)
	if err != nil || decision.Mode != "legacy" {
		t.Fatalf("旧渠道的新消息使用了范围配对：%+v %v", decision, err)
	}
	decision, err = service.Preview(t.Context(), ingress)
	if err != nil || decision.Mode != "legacy" || store.pairingCreates != 0 {
		t.Fatalf("旧历史恢复被身份配对拦截：%+v %v", decision, err)
	}
	ingress.ConfirmedPairingID = "chsp_other"
	decision, err = service.Resolve(t.Context(), ingress)
	if err != nil || decision.Mode != "hold" {
		t.Fatalf("旧消息可以换用其他配对：%+v %v", decision, err)
	}
	ingress.ConfirmedPairingID = "chsp_alice"
	decision, err = service.Resolve(t.Context(), ingress)
	if err != nil || decision.Mode != "execute" || decision.IdentityUUID != "id_catalog" {
		t.Fatalf("匹配的旧确认没有续跑原输入：%+v %v", decision, err)
	}
}

func TestSelfPairingRejectsConcurrentDifferentTarget(t *testing.T) {
	store := &selfPairingStore{acceptanceStore: newAcceptanceStore(), pairings: map[string]db.ScopePairingRecord{}, links: map[string]string{}}
	store.activateErr = db.ErrInvalidState
	service := NewService(store, nil)
	decision, err := service.Resolve(t.Context(), Ingress{
		OrganizationUUID: "org", WorkspaceUUID: "ws", ChannelUUID: "channel", ChannelExternalID: "chn_self",
		ChannelType: "feishu", AppID: "app", ChatType: "p2p", ActorID: "ou_left", DisplayName: "张三", AgentExternalID: "agent_catalog",
	})
	if err != nil || decision.Mode != "hold" || !strings.Contains(decision.Notice, "配对目标已变化") {
		t.Fatalf("并发改到其他目标后仍继续原消息：%+v %v", decision, err)
	}
}

type selfPairingStore struct {
	*acceptanceStore
	pairings    map[string]db.ScopePairingRecord
	links       map[string]string
	version     *int
	legacy      bool
	activateErr error
}

func (s *selfPairingStore) FindExecutionContext(context.Context, string, string) (db.ExecutionContextRecord, error) {
	if s.legacy {
		return db.ExecutionContextRecord{}, db.ErrNotFound
	}
	return db.ExecutionContextRecord{Mode: "pairing", AgentVersion: s.version}, nil
}
func (s *selfPairingStore) FindOpenScopePairing(_ context.Context, channel, kind, app, actor string) (db.ScopePairingRecord, error) {
	for _, row := range s.pairings {
		if row.ChannelUUID == channel && row.ScopeKind == kind && row.PlatformAccount == app && row.RemoteID == actor && row.Status != "unbound" {
			return row, nil
		}
	}
	return db.ScopePairingRecord{}, db.ErrNotFound
}
func (s *selfPairingStore) CreateScopePairing(_ context.Context, p db.InsertScopePairingParams) (db.ScopePairingRecord, error) {
	row := db.ScopePairingRecord{ExternalID: p.ExternalID, ScopeKind: p.ScopeKind, ChannelUUID: p.ChannelUUID,
		PlatformAccount: p.PlatformAccount, RemoteID: p.RemoteID, DisplayName: p.DisplayName, Status: "pending"}
	s.pairings[p.ExternalID] = row
	return row, nil
}
func (s *selfPairingStore) FindScopePairing(_ context.Context, _, id string) (db.ScopePairingRecord, error) {
	if row, ok := s.pairings[id]; ok {
		return row, nil
	}
	return db.ScopePairingRecord{}, db.ErrNotFound
}
func (s *selfPairingStore) CreateBusinessIdentity(_ context.Context, p db.InsertIdentityParams) (db.IdentityRecord, error) {
	for _, row := range s.identities {
		if row.Namespace == p.Namespace && row.ExternalSubjectID == p.ExternalSubjectID {
			return db.IdentityRecord{}, db.ErrDuplicate
		}
	}
	row := db.IdentityRecord{ExternalID: p.ExternalID, UUID: p.UUID, Enabled: p.Enabled, Namespace: p.Namespace, ExternalSubjectID: p.ExternalSubjectID, DisplayName: p.DisplayName}
	s.identities[p.UUID] = row
	return row, nil
}
func (s *selfPairingStore) ListBusinessIdentities(_ context.Context, p db.ListIdentityParams) ([]db.IdentityRecord, error) {
	for _, row := range s.identities {
		if row.Namespace == p.Namespace && row.ExternalSubjectID == p.Subject {
			return []db.IdentityRecord{row}, nil
		}
	}
	return nil, nil
}
func (s *selfPairingStore) ActivateScopePairingByID(_ context.Context, p db.ActivateScopePairingParams) error {
	if s.activateErr != nil {
		err := s.activateErr
		s.activateErr = nil
		row := s.pairings[p.ExternalID]
		other := "id_other"
		row.Status = "active"
		row.IdentityUUID = &other
		row.AgentExternalID = "agent_other"
		s.pairings[p.ExternalID] = row
		return err
	}
	row := s.pairings[p.ExternalID]
	row.IdentityUUID, row.AgentExternalID, row.AgentVersion = &p.IdentityUUID, p.AgentExternalID, p.AgentVersion
	row.Revision, row.Status = 1, "active"
	s.pairings[p.ExternalID] = row
	return nil
}
func (s *selfPairingStore) FindPersonalIdentityByActor(ctx context.Context, _, workspace, _, app, actor string) (db.IdentityRecord, error) {
	return s.FindBusinessIdentityByUUID(ctx, workspace, s.links[app+":"+actor])
}
func (s *selfPairingStore) ClaimPersonalIdentityByActor(_ context.Context, _, _, _, app, actor, identity string) error {
	s.links[app+":"+actor] = identity
	return nil
}

func (s *selfPairingStore) IsPersonalIdentity(_ context.Context, _, identity string) (bool, error) {
	for _, owner := range s.links {
		if owner == identity {
			return true, nil
		}
	}
	return false, nil
}

func TestPersonalActorNameBusy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &selfPairingStore{acceptanceStore: newAcceptanceStore(), links: map[string]string{}}
		s := NewService(store, nil)
		in := Ingress{OrganizationUUID: "org", WorkspaceUUID: "ws", ChannelType: "feishu", AppID: "app"}
		started := make(chan string, maxActorNameLookups+1)
		if err := s.UseActorNameResolver(func(ctx context.Context, actor Ingress) string {
			started <- actor.ActorID
			<-ctx.Done()
			return ""
		}); err != nil {
			t.Fatal(err)
		}
		for i := range maxActorNameLookups + 1 {
			in.ActorID = "ou_" + strconv.Itoa(i)
			if _, err := s.PersonalActorIdentity(t.Context(), in, true); err != nil {
				t.Fatal(err)
			}
		}
		synctest.Wait()
		if len(started) != maxActorNameLookups {
			t.Fatalf("后台查名并发数错误: %d", len(started))
		}
		for range maxActorNameLookups {
			if <-started == in.ActorID {
				t.Fatal("满载时应跳过最后一次查名")
			}
		}
		time.Sleep(6 * time.Second)
		if _, err := s.PersonalActorIdentity(t.Context(), in, true); err != nil {
			t.Fatal(err)
		}
		time.Sleep(6 * time.Second)
		if len(started) != 1 || <-started != in.ActorID {
			t.Fatal("空闲后新消息未重新触发查名")
		}
	})
}

func TestPersonalActorDisplayNameRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &selfPairingStore{acceptanceStore: newAcceptanceStore(), links: map[string]string{}}
		s := NewService(store, nil)
		in := Ingress{OrganizationUUID: "org", WorkspaceUUID: "ws", ChannelType: "feishu", AppID: "app", ActorID: "ou_a", DisplayName: "ou_a"}
		calls := 0
		if err := s.UseActorNameResolver(func(context.Context, Ingress) string {
			calls++
			if calls == 1 {
				return ""
			}
			return "张三"
		}); err != nil {
			t.Fatal(err)
		}
		check := func(create bool, want string) db.IdentityRecord {
			t.Helper()
			row, err := s.PersonalActorIdentity(t.Context(), in, create)
			synctest.Wait()
			if err != nil || row.DisplayName != want || row.ExternalSubjectID != in.ActorID {
				t.Fatalf("个人身份姓名错误: %+v %v", row, err)
			}
			return row
		}
		first := check(true, "ou_a")
		for range 4 {
			check(true, "ou_a")
		}
		if calls != 1 {
			t.Fatalf("连续 5 条消息查名 %d 次", calls)
		}
		time.Sleep(time.Minute)
		check(false, "ou_a")
		if calls != 1 {
			t.Fatal("只读操作触发了查名")
		}
		if check(true, "ou_a").UUID != first.UUID {
			t.Fatal("补齐姓名不应新建身份")
		}
		time.Sleep(time.Minute)
		check(true, "张三")
		in.ActorID, in.DisplayName = "ou_b", "自定义"
		check(true, "自定义")
		if calls != 2 {
			t.Fatalf("已有姓名时不应再查飞书，调用 %d 次", calls)
		}
	})
}

func TestPersonalActorNameDoesNotBlock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &selfPairingStore{acceptanceStore: newAcceptanceStore(), links: map[string]string{}}
		s := NewService(store, nil)
		in := Ingress{OrganizationUUID: "org", WorkspaceUUID: "ws", ChannelType: "feishu", AppID: "app", ActorID: "ou_a"}
		release := make(chan struct{})
		calls := 0
		if err := s.UseActorNameResolver(func(ctx context.Context, _ Ingress) string {
			calls++
			<-release
			if ctx.Err() != nil {
				t.Error("消息结束不应取消后台查名")
			}
			return "张三"
		}); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		first, err := s.PersonalActorIdentity(ctx, in, true)
		cancel()
		synctest.Wait()
		if err != nil || first.DisplayName != in.ActorID || calls != 1 {
			t.Fatalf("首次创建应立即返回原始 ID 并启动查名: %+v %v, 调用 %d 次", first, err, calls)
		}
		next, err := s.PersonalActorIdentity(t.Context(), in, true)
		synctest.Wait()
		if err != nil || next.UUID != first.UUID || next.DisplayName != in.ActorID || calls != 1 {
			t.Fatalf("查询期间未复用已有身份: %+v %v, 调用 %d 次", next, err, calls)
		}
		close(release)
		synctest.Wait()
		row, err := s.PersonalActorIdentity(t.Context(), in, false)
		if err != nil || row.DisplayName != "张三" || first.DisplayName != in.ActorID {
			t.Fatalf("后台回填姓名错误: %+v %v", row, err)
		}
	})
}

func TestGroupSelfPairing(t *testing.T) {
	store := &selfPairingStore{acceptanceStore: newAcceptanceStore(), pairings: map[string]db.ScopePairingRecord{}, version: new(4)}
	service := NewService(store, nil)
	if err := service.UseActorNameResolver(func(context.Context, Ingress) string {
		t.Fatal("群身份不应查询发送者姓名")
		return ""
	}); err != nil {
		t.Fatal(err)
	}
	in := Ingress{
		OrganizationUUID: "org", WorkspaceUUID: "ws", ChannelUUID: "channel", ChannelExternalID: "chn_self",
		ChannelType: "feishu", ChannelMode: "pairing", AppID: "app", ChatType: "group", RemoteID: "oc_left",
		ActorID: "ou_a", DisplayName: "ou_a", AgentExternalID: "agent_catalog", ScopeKey: "chat:oc_left",
		PersonalVaultID: "vlt_alice", PersonalActive: true, SharedVaultIDs: []string{"vlt_left"},
	}
	preview, err := service.Preview(t.Context(), in)
	if err != nil || preview.Mode != "hold" || len(store.pairings) != 0 {
		t.Fatalf("预览不应创建群配对：%+v %v", preview, err)
	}
	store.pairingEnvironmentErr = db.ErrNotFound
	held, err := service.Resolve(t.Context(), in)
	if err != nil || held.Mode != "hold" || len(store.pairings) != 1 || !strings.Contains(held.Notice, "环境") {
		t.Fatalf("没有环境时应保留待配对记录：%+v %v", held, err)
	}
	store.pairingEnvironmentErr = nil
	first, err := service.Resolve(t.Context(), in)
	if err != nil || first.Mode != "execute" || first.AgentVersion != 4 || first.PersonalVaultID != "" || len(first.VaultIDs) != 1 || first.VaultIDs[0] != "vlt_left" {
		t.Fatalf("群聊未使用渠道版本和共享凭据执行：%+v %v", first, err)
	}
	store.version = new(6)
	if d, err := service.Resolve(t.Context(), in); err != nil || d.AgentVersion != 6 || d.PairingExternalID != first.PairingExternalID {
		t.Fatalf("已有群配对没有继承新的渠道版本：%+v %v", d, err)
	}
	identity := store.identities[first.IdentityUUID]
	if identity.ExternalSubjectID != in.RemoteID || identity.DisplayName == in.ActorID || len(store.links) != 0 {
		t.Fatalf("群身份错误：%+v", identity)
	}
	in.ActorID, in.ScopeKey, in.AgentExternalID = "ou_b", "thread:oc_left:topic", "agent_new"
	again, err := service.Resolve(t.Context(), in)
	if err != nil || again.IdentityUUID != first.IdentityUUID || again.PairingExternalID != first.PairingExternalID || again.AgentExternalID != first.AgentExternalID || again.ScopeKey == first.ScopeKey {
		t.Fatalf("跨成员和话题未复用群配对：%+v %v", again, err)
	}
	in.PersonalOAuth = true
	for _, actor := range []string{"alice", "bob"} {
		in.ActorID, in.PersonalVaultID, in.ScopeKey = actor, "vlt_"+actor, "thread:oc_left:topic:actor:"+actor
		d, err := service.Resolve(t.Context(), in)
		if err != nil || d.Mode != "execute" || d.PairingExternalID != first.PairingExternalID || d.PersonalVaultID != in.PersonalVaultID || !slices.Equal(d.VaultIDs, []string{in.PersonalVaultID, "vlt_left"}) {
			t.Fatalf("群成员未使用自己的个人授权：%+v %v", d, err)
		}
	}
	in.PersonalActive = false
	if d, err := service.Resolve(t.Context(), in); err != nil || d.Mode != "hold" {
		t.Fatalf("个人授权缺失仍能执行：%+v %v", d, err)
	}
	in.PersonalOAuth = false
	in.RemoteID, in.ScopeKey = "oc_right", "chat:oc_right"
	other, err := service.Resolve(t.Context(), in)
	if err != nil || other.Mode != "execute" || other.IdentityUUID == first.IdentityUUID {
		t.Fatalf("不同群未隔离：%+v %v", other, err)
	}
	identity.Enabled = false
	store.identities[first.IdentityUUID] = identity
	row := store.pairings[first.PairingExternalID]
	row.Status = "unbound"
	store.pairings[first.PairingExternalID] = row
	in.RemoteID, in.ScopeKey = "oc_left", "chat:oc_left"
	held, err = service.Resolve(t.Context(), in)
	if err != nil || held.Mode != "hold" || !strings.Contains(held.Notice, "停用") {
		t.Fatalf("重新配对绕过群身份停用：%+v %v", held, err)
	}
}

func TestLegacyFeishuGroupPairingKeepsDirectMode(t *testing.T) {
	store := &selfPairingStore{acceptanceStore: newAcceptanceStore(), pairings: map[string]db.ScopePairingRecord{}, legacy: true}
	service := NewService(store, nil)
	in := Ingress{OrganizationUUID: "org", WorkspaceUUID: "ws", ChannelUUID: "channel", ChannelExternalID: "chn_legacy",
		ChannelType: "feishu", ChannelMode: "pairing", AppID: "app", ChatType: "p2p", ActorID: "ou_a", RemoteID: "oc_group",
		AgentExternalID: "agent_catalog", AgentVersion: new(2)}
	direct, err := service.Resolve(t.Context(), in)
	if err != nil || direct.Mode != "legacy" {
		t.Fatalf("旧渠道私聊被改变：%+v %v", direct, err)
	}
	in.ChatType, in.ChannelMode = "group", "open"
	open, err := service.Resolve(t.Context(), in)
	if err != nil || open.Mode != "legacy" {
		t.Fatalf("开放渠道被改变：%+v %v", open, err)
	}
	in.ChannelMode = "pairing"
	group, err := service.Resolve(t.Context(), in)
	if err != nil || group.Mode != "execute" || group.AgentVersion != 2 || group.PairingExternalID == "" {
		t.Fatalf("配对渠道没有自动绑定群身份：%+v %v", group, err)
	}
	preview, err := service.Preview(t.Context(), in)
	if err != nil || preview.IdentityUUID != group.IdentityUUID {
		t.Fatalf("历史预览未沿用群身份：%+v %v", preview, err)
	}
}
