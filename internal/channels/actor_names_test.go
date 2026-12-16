package channels

import (
	"context"
	"maps"
	"slices"
	"testing"

	"github.com/superduck-ai/open-managed-agents/internal/auth"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type actorNameStore struct {
	fakeLocalStore
	scope     db.ChannelInputScope
	requested []string
}

func (s *actorNameStore) ListChannelActorUnionIDs(_ context.Context, scope db.ChannelInputScope, ids []string) ([]db.ChannelActorUnionID, error) {
	s.requested = ids
	if scope != s.scope {
		return nil, nil
	}
	return []db.ChannelActorUnionID{{ActorID: "ou_group", UnionID: "on_group"}}, nil
}

func (s *actorNameStore) ListChannelSessionActors(context.Context, db.ChannelRecord, []string) ([]db.ChannelSessionActor, error) {
	return []db.ChannelSessionActor{{ActorID: "ou_direct", DisplayName: "张三"}, {ActorID: "ou_group"}, {ActorID: "ou_legacy"}}, nil
}

func TestSessionActorsUsePersonalNamesAndResolveGroupMembers(t *testing.T) {
	record := db.ChannelRecord{OrganizationUUID: "org", UUID: "uuid", ExternalID: "ch", WorkspaceUUID: "ws", AppID: "app", ChannelType: "feishu"}
	store := &actorNameStore{fakeLocalStore: fakeLocalStore{records: []db.ChannelRecord{record}}, scope: channelInputScope(record)}
	local := testLocalService(store, nil, nil, nil)
	service := &Service{local: local}
	in := channelIngress(record, &channelMessage{UserID: "ou_group"}, "")
	if service.ActorName(t.Context(), in) != "" || store.requested != nil {
		t.Fatal("未配置平台应用时应保留原始 ID")
	}
	local.feishuNames = func(_ context.Context, ids []string) map[string]string {
		if !slices.Equal(ids, []string{"on_group"}) {
			t.Fatalf("只能用来源用户的 union_id 查询平台通讯录: %v", ids)
		}
		return map[string]string{"on_group": "李四"}
	}
	other := in
	other.AppID = "old"
	if service.ActorName(t.Context(), other) != "" {
		t.Fatal("不能用新应用解析旧用户")
	}
	other = in
	other.WorkspaceUUID = "other"
	if service.ActorName(t.Context(), other) != "" {
		t.Fatal("不能跨工作区解析姓名")
	}
	names, err := local.sessionActorNames(t.Context(), auth.Principal{WorkspaceUUID: "ws"}, "agent", "ch", []string{"s1", "s2"})
	if err != nil || !maps.Equal(names, map[string]string{"ou_direct": "张三", "ou_group": "李四"}) || !slices.Equal(store.requested, []string{"ou_group", "ou_legacy"}) {
		t.Fatalf("来源用户查询错误: %v %v %v", names, store.requested, err)
	}
	if service.ActorName(t.Context(), in) != "李四" {
		t.Fatal("个人身份无法使用平台应用解析姓名")
	}
}
