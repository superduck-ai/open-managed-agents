package db

import (
	"testing"

	"github.com/superduck-ai/yourbatis"
)

func TestChannelRegistrationMenuResult(t *testing.T) {
	params := updateChannelRegistrationParams{Phase: "bound", MenuSetupMessage: "菜单尚待发布", ExternalID: "chrq_test", OrganizationUUID: "org", WorkspaceUUID: "workspace"}
	query := buildChannelRegistrationMapperTransitionRegistration(yourbatis.DialectPostgres, params)
	assertMapperSQLContains(t, query, "menu_setup_message = $2")
	assertMapperSQLContains(t, query, "AND organization_uuid = $11 AND workspace_uuid = $12 AND phase = 'waiting'")
	if query.Args[1].Value != params.MenuSetupMessage || query.Args[10].Value != params.OrganizationUUID || query.Args[11].Value != params.WorkspaceUUID {
		t.Fatalf("菜单结果或租户绑定不正确：%v", query.Args)
	}
}
