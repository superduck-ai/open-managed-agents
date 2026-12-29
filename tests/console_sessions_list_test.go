//go:build integration || e2e || e2b_integration

package tests

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestConsoleSessionsListPaginationAndWorkspaceScope(t *testing.T) {
	app := newTestAppWithStore(t, nil, newFakeStore("console-sessions-list"))
	defer app.close()

	cookies := app.platformLoginCookies(t, "console-sessions-list-"+uniqueAdminSuffix()+"@example.com")
	org := responseCookie(cookies, "lastActiveOrg").Value
	wsA := createPlatformWorkspace(t, app, cookies, org, "Sessions A "+uniqueAdminSuffix())
	wsB := createPlatformWorkspace(t, app, cookies, org, "Sessions B "+uniqueAdminSuffix())

	agentA := createPlatformAgentInWorkspace(t, app, cookies, org, wsA, "Console Sessions Agent A")
	envA := createPlatformEnvironmentInWorkspace(t, app, cookies, org, wsA)
	agentB := createPlatformAgentInWorkspace(t, app, cookies, org, wsB, "Console Sessions Agent B")
	envB := createPlatformEnvironmentInWorkspace(t, app, cookies, org, wsB)

	createWorkspaceSession := func(workspaceID, agentID, envID, title string) (string, string) {
		t.Helper()
		payload := fmt.Sprintf(`{"agent":%q,"environment_id":%q,"title":%q}`, agentID, envID, title)
		resp := app.platformRequestWithHeaders(t, http.MethodPost, "/v1/sessions?beta=true", strings.NewReader(payload), cookies, map[string]string{
			"X-Organization-UUID": org,
			"X-Workspace-ID":      workspaceID,
		})
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("create session %q in %q status = %d: %s", title, workspaceID, resp.StatusCode, readAll(t, resp.Body))
		}
		var created sessionAPIResponse
		decodeJSON(t, resp.Body, &created)
		var rowUUID string
		if err := app.pool.QueryRow(t.Context(), `SELECT uuid::text FROM sessions WHERE external_id = $1`, created.ID).Scan(&rowUUID); err != nil {
			t.Fatalf("lookup session %q uuid: %v", created.ID, err)
		}
		return created.ID, rowUUID
	}

	firstID, firstUUID := createWorkspaceSession(wsA, agentA, envA, "Tie one")
	secondID, secondUUID := createWorkspaceSession(wsA, agentA, envA, "Tie two")
	thirdID, _ := createWorkspaceSession(wsA, agentA, envA, "Newest created oldest updated")
	otherID, _ := createWorkspaceSession(wsB, agentB, envB, "Other workspace session")

	tieLowID, tieHighID := firstID, secondID
	if firstUUID > secondUUID {
		tieLowID, tieHighID = secondID, firstID
	}

	base := time.Date(2026, time.August, 1, 10, 0, 0, 0, time.UTC)
	sameUpdated := base.Add(2 * time.Hour)
	olderUpdated := base.Add(1 * time.Hour)

	setTimestamps := func(externalID string, createdAt, updatedAt time.Time) {
		t.Helper()
		if _, err := app.pool.Exec(t.Context(), `UPDATE sessions SET created_at = $1, updated_at = $2 WHERE external_id = $3`, createdAt, updatedAt, externalID); err != nil {
			t.Fatalf("update timestamps for %q: %v", externalID, err)
		}
	}
	setTimestamps(tieLowID, base.Add(20*time.Minute), sameUpdated)
	setTimestamps(tieHighID, base.Add(10*time.Minute), sameUpdated)
	setTimestamps(thirdID, base.Add(30*time.Minute), olderUpdated)
	setTimestamps(otherID, base.Add(40*time.Minute), sameUpdated.Add(time.Hour))

	wsAPath := "/api/console/organizations/" + org + "/workspaces/" + wsA + "/sessions"
	wsBPath := "/api/console/organizations/" + org + "/workspaces/" + wsB + "/sessions"
	conflictingWsBHeader := map[string]string{"X-Workspace-ID": wsB}

	assertPaginatedOrder := func(query string, wantIDs []string) string {
		t.Helper()
		var firstCursor string
		cursor := ""
		for i, wantID := range wantIDs {
			target := wsAPath + "?limit=1"
			if query != "" {
				target += "&" + query
			}
			if cursor != "" {
				target += "&page=" + url.QueryEscape(cursor)
			}
			resp := app.platformRequestWithHeaders(t, http.MethodGet, target, nil, cookies, conflictingWsBHeader)
			body := readAll(t, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("GET %s status = %d: %s", target, resp.StatusCode, body)
			}
			var page sessionPageAPIResponse
			decodeJSON(t, strings.NewReader(string(body)), &page)
			if len(page.Data) != 1 || page.Data[0].ID != wantID {
				t.Fatalf("GET %s page %d = %+v, want [%s]", target, i, page.Data, wantID)
			}
			wantNext := i < len(wantIDs)-1
			if (page.NextPage != nil) != wantNext {
				t.Fatalf("GET %s page %d next_page = %v, want non-nil=%t", target, i, page.NextPage, wantNext)
			}
			if page.NextPage != nil {
				if firstCursor == "" {
					firstCursor = *page.NextPage
				}
				cursor = *page.NextPage
			}
		}
		return firstCursor
	}

	updatedCursor := assertPaginatedOrder("", []string{tieHighID, tieLowID, thirdID})
	assertPaginatedOrder("sort_by=created_at", []string{thirdID, tieLowID, tieHighID})

	mismatchResp := app.platformRequestWithHeaders(t, http.MethodGet, wsAPath+"?sort_by=created_at&page="+url.QueryEscape(updatedCursor), nil, cookies, nil)
	mismatchResp.Body.Close()
	if mismatchResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("mismatched console cursor status = %d, want 400", mismatchResp.StatusCode)
	}

	v1Resp := app.platformRequestWithHeaders(t, http.MethodGet, "/v1/sessions?beta=true&page="+url.QueryEscape(updatedCursor), nil, cookies, map[string]string{
		"X-Organization-UUID": org,
		"X-Workspace-ID":      wsA,
	})
	v1Resp.Body.Close()
	if v1Resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("v1 sessions with console cursor status = %d, want 400", v1Resp.StatusCode)
	}

	wsBResp := app.platformRequestWithHeaders(t, http.MethodGet, wsBPath+"?limit=10", nil, cookies, map[string]string{"X-Workspace-ID": wsA})
	wsBBody := readAll(t, wsBResp.Body)
	wsBResp.Body.Close()
	if wsBResp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d: %s", wsBPath, wsBResp.StatusCode, wsBBody)
	}
	var wsBPage sessionPageAPIResponse
	decodeJSON(t, strings.NewReader(string(wsBBody)), &wsBPage)
	if len(wsBPage.Data) != 1 || wsBPage.Data[0].ID != otherID || wsBPage.NextPage != nil {
		t.Fatalf("wsB page = %+v, want only [%s]", wsBPage, otherID)
	}
}
