package channels

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"github.com/superduck-ai/open-managed-agents/internal/identities"
)

type actorNameAdapter struct {
	channelAdapter
	requested []string
}

func (a *actorNameAdapter) ActorNames(_ context.Context, ids []string) map[string]string {
	a.requested = append(a.requested, ids...)
	return map[string]string{"ou_group": "李四"}
}

type actorNameStore struct {
	fakeLocalStore
}

func (s *actorNameStore) ListChannelSessionActors(context.Context, db.ChannelRecord, []string) ([]db.ChannelSessionActor, error) {
	return []db.ChannelSessionActor{{ActorID: "ou_direct", DisplayName: "张三"}, {ActorID: "ou_group"}}, nil
}

func TestSessionActorsUsePersonalNamesAndResolveGroupMembers(t *testing.T) {
	record := db.ChannelRecord{ExternalID: "ch", WorkspaceUUID: "ws", AppID: "app", ChannelType: "feishu"}
	store := &actorNameStore{fakeLocalStore{records: []db.ChannelRecord{record}}}
	adapter := &actorNameAdapter{}
	runtime := testRuntimeSupervisor(nil, nil, nil, nil)
	runtime.workers["ch"] = &channelWorker{record: record, adapter: adapter}
	service := &Service{supervisor: runtime}
	in := identities.Ingress{ChannelExternalID: "ch", AppID: "old", WorkspaceUUID: "ws", ActorID: "ou_group"}
	if service.ActorName(t.Context(), in) != "" {
		t.Fatal("不能用新应用解析旧用户")
	}
	in.AppID, in.WorkspaceUUID = "app", "other"
	if service.ActorName(t.Context(), in) != "" {
		t.Fatal("不能跨工作区解析姓名")
	}
	local := testLocalService(store, nil, runtime, nil)
	names, err := local.sessionActorNames(t.Context(), auth.Principal{WorkspaceUUID: "ws"}, "agent", "ch", []string{"s1", "s2"})
	if err != nil || !maps.Equal(names, map[string]string{"ou_direct": "张三", "ou_group": "李四"}) || !slices.Equal(adapter.requested, []string{"ou_group"}) {
		t.Fatalf("来源用户查询错误: %v %v %v", names, adapter.requested, err)
	}
	in.WorkspaceUUID = "ws"
	if service.ActorName(t.Context(), in) != "李四" {
		t.Fatal("个人身份无法使用同一渠道解析姓名")
	}
}
