package sandboxcost

import (
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type sessionTally struct {
	session       db.Session
	sum           currencySum
	asOf          time.Time
	provisional   bool
	awaitingPrice bool
	err           error
}

func (t *sessionTally) add(amount, currency string, asOf time.Time) {
	if t.err != nil {
		return
	}
	if err := t.sum.add(amount, currency); err != nil {
		t.err = err
		return
	}
	t.asOf = later(t.asOf, asOf)
}

type pendingSandbox struct {
	session db.Session
	sandbox db.SessionSandboxCost
}

type sessionScope struct {
	organizationUUID string
	workspaceUUID    string
}

func sessionScopes(sessions []db.Session) map[sessionScope][]string {
	scopes := map[sessionScope][]string{}
	for _, session := range sessions {
		scope := sessionScope{organizationUUID: session.OrganizationUUID, workspaceUUID: session.WorkspaceUUID}
		scopes[scope] = append(scopes[scope], session.UUID)
	}
	return scopes
}
