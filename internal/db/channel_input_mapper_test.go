package db

import (
	"testing"

	"github.com/superduck-ai/yourbatis"
)

func TestChannelOAuthOriginMapper(t *testing.T) {
	executor := newMapperTestExecutor(t, mapperTestResponse{columns: []string{"uuid"}})
	_, ok, err := NewChannelInputMapper(executor).OAuthOrigin(t.Context(), ChannelInputScope{}, "scope", "session")
	if err != nil || ok {
		t.Fatalf("empty origin: %t %v", ok, err)
	}
	scope := []string{"scope.OrganizationUUID", "scope.WorkspaceUUID", "scope.ChannelUUID", "scope.ChannelType", "scope.AccountID"}
	args := append(scope, "scopeKey", "sessionID", "scope.OrganizationUUID", "scope.WorkspaceUUID", "sessionID")
	args = append(args, scope...)
	assertMapperBuilderContract(t, mapperBuilderContract{statement: executor.statement, bound: executor.bound, wantID: "ChannelInputMapper.OAuthOrigin", wantKind: yourbatis.StatementSelect, wantArgumentNames: append(args, "scopeKey"), wantSQLFragments: []string{"ORDER BY e.id DESC LIMIT 1", "'user.interrupt'", "NOT EXISTS", "n.payload->'oauth_turn' IS NULL"}})
}

func TestChannelInputMapperLockScope(t *testing.T) {
	assertMapperBuilderContract(t, mapperBuilderContract{
		statement: channelInputMapperLockScopeStatement,
		bound:     buildChannelInputMapperLockScope(yourbatis.DialectPostgres, "channel-input/org/ws/channel/chat"),
		wantID:    "ChannelInputMapper.LockScope", wantKind: yourbatis.StatementSelect,
		wantArgumentNames: []string{"lockKey"},
		wantSQLFragments:  []string{"pg_advisory_xact_lock(hashtextextended($1, 0))"},
	})
}
