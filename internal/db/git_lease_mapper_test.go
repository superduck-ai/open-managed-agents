package db

import (
	"strings"
	"testing"

	"github.com/superduck-ai/yourbatis"
)

func TestGitLeaseMapperScopesToTheLiveSandbox(t *testing.T) {
	bound := buildGitLeaseMapperFindScope(yourbatis.DialectPostgres, "org-uuid", "workspace-uuid", "sesn_1", "sandbox-uuid")
	if len(bound.Args) != 4 {
		t.Fatalf("bound argument count = %d, want 4", len(bound.Args))
	}
	for _, fragment := range []string{
		"sandbox.uuid = $1", "sandbox.organization_uuid = $2", "sandbox.workspace_uuid = $3", "s.external_id = $4",
		"sandbox.state IN ('creating', 'running')", "s.status <> 'terminated'", "s.archived_at IS NULL", "s.deleted_at IS NULL",
		"work.session_uuid", "e.deleted_at IS NULL",
	} {
		if !strings.Contains(bound.SQL, fragment) {
			t.Errorf("query misses %q:\n%s", fragment, bound.SQL)
		}
	}
}
