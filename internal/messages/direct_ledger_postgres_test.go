//go:build integration

package messages

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/superduck-ai/open-managed-agents/internal/billing"
	"github.com/superduck-ai/open-managed-agents/internal/config"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type crashLedger struct {
	*db.DB
	phase string
}

func (l crashLedger) ArmHarnessLLM(ctx context.Context, a db.HarnessLLMAttempt) error {
	err := l.DB.ArmHarnessLLM(ctx, a)
	if err == nil && l.phase == "armed" {
		os.Exit(71)
	}
	return err
}

func (l crashLedger) ObserveHarnessLLM(ctx context.Context, a db.HarnessLLMAttempt, e db.HarnessLLMEvidence) error {
	if l.phase == "received" {
		os.Exit(71)
	}
	err := l.DB.ObserveHarnessLLM(ctx, a, e)
	if err == nil && l.phase == "committed" {
		os.Exit(71)
	}
	return err
}

func openShadowDB(t *testing.T, dsn string) *db.DB {
	t.Helper()
	store, err := db.OpenExisting(t.Context(), config.Config{Database: config.DatabaseConfig{URL: dsn}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return store
}

func TestDirectLedgerCrashPostgres(t *testing.T) {
	if phase := os.Getenv("OMA_LEDGER_CRASH_PHASE"); phase != "" {
		store := openShadowDB(t, os.Getenv("OMA_LEDGER_TEST_URL"))
		client := shadowTestClient(os.Getenv("OMA_LEDGER_TEST_SERVER"), crashLedger{store, phase})
		sendShadowRequest(t, client)
		t.Fatal("crash boundary not reached")
	}
	raw := os.Getenv("TEST_MIGRATION_DATABASE_URL")
	if raw == "" {
		t.Skip("requires isolated PostgreSQL")
	}
	ctx := t.Context()
	admin, err := pgx.Connect(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	schema := "ledger_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	}()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	store := openShadowDB(t, u.String())
	if err = store.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	var received db.HarnessLLMAttempt
	var tokens atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		tokens.Add(4)
		_, _ = io.WriteString(w, shadowResponse)
	}))
	defer server.Close()
	for _, tc := range []struct {
		phase                      string
		observed, pending, settled int64
	}{
		{"armed", 0, 1, 0}, {"received", 4, 2, 0}, {"committed", 8, 2, 4},
	} {
		timeout, cancel := context.WithTimeout(ctx, 20*time.Second)
		cmd := exec.CommandContext(timeout, os.Args[0], "-test.run=^TestDirectLedgerCrashPostgres$")
		cmd.Env = append(os.Environ(), "OMA_LEDGER_CRASH_PHASE="+tc.phase, "OMA_LEDGER_TEST_URL="+u.String(), "OMA_LEDGER_TEST_SERVER="+server.URL)
		out, runErr := cmd.CombinedOutput()
		cancel()
		var exit *exec.ExitError
		if !errors.As(runErr, &exit) || exit.ExitCode() != 71 {
			t.Fatalf("%s: %v %s", tc.phase, runErr, out)
		}
		var pending, settled int64
		if err = admin.QueryRow(ctx, "SELECT sum(pending)::bigint,(sum(cost_usd)*100)::bigint FROM "+schema+".harness_token_totals").Scan(&pending, &settled); err != nil {
			t.Fatal(err)
		}
		if tc.phase == "received" {
			err = admin.QueryRow(ctx, "SELECT uuid,operation_uuid,organization_uuid,workspace_uuid,session_uuid FROM "+schema+".harness_llm_attempts ORDER BY created_at DESC LIMIT 1").Scan(&received.UUID, &received.OperationUUID, &received.Ref.OrganizationUUID, &received.Ref.WorkspaceUUID, &received.Ref.SessionUUID)
			if err != nil {
				t.Fatal(err)
			}
		}
		if tokens.Load() != tc.observed || pending != tc.pending || settled != tc.settled {
			t.Fatalf("%s: observed=%d pending=%d settled=%d", tc.phase, tokens.Load(), pending, settled)
		}
	}
	evidence := db.HarnessLLMEvidence{Usage: billing.Usage{InputTokens: new(int64(3)), OutputTokens: new(int64(1))}}
	for range 2 {
		if err = store.ObserveHarnessLLM(ctx, received, evidence); err != nil {
			t.Fatal(err)
		}
	}
	var matches bool
	err = admin.QueryRow(ctx, "SELECT sum(pending)=1 AND sum(cost_usd)*100=$1 FROM "+schema+".harness_token_totals", tokens.Load()).Scan(&matches)
	if err != nil || !matches {
		t.Fatalf("late evidence mismatch: %v", err)
	}
}
