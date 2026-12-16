//go:build integration

package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/superduck-ai/open-managed-agents/internal/testutil/harnesstrace"
)

func parkedProvisionForTest(t *testing.T, maxAttempts int) (*DB, HarnessToolExecution, HarnessSandboxProvision, *sql.DB) {
	t.Helper()
	ctx, database, store, claim := newHarnessControlTurn(t)
	completeHarnessControlModel(t, store, claim, HarnessTool{
		CallID: "toolu_park_1", Name: "Bash", Arguments: json.RawMessage(`{"command":"echo ok"}`),
	})

	dispatchable, err := store.ListDispatchableHarnessToolExecutions(ctx, 16)
	if err != nil || len(dispatchable) != 1 {
		t.Fatalf("dispatchable = (%+v, %v), want 1", dispatchable, err)
	}
	item := dispatchable[0]

	park, err := store.ParkHarnessToolWaitingSandbox(ctx, item.Turn, item.ToolUUID, item.DispatchAttempt, claim.CodeSession.UUID, 4*time.Minute, maxAttempts)
	if err != nil || park.Outcome != HarnessSandboxParkParked || !park.ShouldPublish || park.Provision.Generation != 1 {
		t.Fatalf("park = (%+v, %v), want parked gen=1 should_publish=true", park, err)
	}
	if err := store.MarkHarnessSandboxProvisionPublished(ctx, park.Provision.CodeSessionUUID, park.Provision.Generation, park.Provision.Attempt); err != nil {
		t.Fatal(err)
	}

	return store, item, park.Provision, database
}

func boundProvisionForTest(t *testing.T) (*DB, HarnessSandboxProvisionClaim, HarnessToolExecution, string, string, *sql.DB) {
	t.Helper()
	store, item, p, database := parkedProvisionForTest(t, 3)
	claimed, worker, sandbox, err := claimAndBindForTest(t, store, p, 0)
	if err != nil {
		t.Fatal(err)
	}
	return store, claimed, item, worker, sandbox, database
}

func claimAndBindForTest(t *testing.T, store *DB, p HarnessSandboxProvision, attempt int) (HarnessSandboxProvisionClaim, string, string, error) {
	ctx := t.Context()
	worker1 := uuid.NewString()
	claimed, err := store.ClaimHarnessSandboxProvision(ctx, p.SessionUUID, p.CodeSessionUUID, p.Generation, attempt, worker1, 30*time.Second)
	if err != nil || claimed.Outcome != HarnessSandboxProvisionClaimClaimed {
		return claimed, "", "", fmt.Errorf("claim = (%+v, %v), want claimed", claimed, err)
	}

	sbxUUID := uuid.NewString()
	createdSbx, bound, err := store.BindCreatingSandboxToProvision(ctx, claimed.Provision.UUID, claimed.Provision.SessionUUID, claimed.Provision.CodeSessionUUID, p.Generation, attempt, worker1, EnvironmentSandbox{
		UUID: sbxUUID, ExternalID: "envsbx_" + uuid.NewString()[:8],
		OrganizationUUID: claimed.CodeSession.OrganizationUUID, WorkspaceUUID: claimed.CodeSession.WorkspaceUUID,
		EnvironmentUUID: claimed.CodeSession.EnvironmentUUID, EnvironmentExternalID: claimed.CodeSession.EnvironmentExternalID,
		Provider: "e2b", Template: "managed-agent-sandbox", State: "creating", Metadata: json.RawMessage(`{}`), CreatedAt: time.Now().UTC(),
	})
	if err != nil || !bound || createdSbx.UUID != sbxUUID || createdSbx.WorkUUID != nil {
		return claimed, "", "", fmt.Errorf("bind creating sandbox = (%+v, %t, %v)", createdSbx, bound, err)
	}

	return claimed, worker1, sbxUUID, nil
}

func TestHarnessSandboxProvisionCreationCrashPostgres(t *testing.T) {
	ctx := t.Context()
	store, claimed, _, worker, sandbox, database := boundProvisionForTest(t)
	p := claimed.Provision
	creation := HarnessSandboxCreation{WorkspaceUUID: p.WorkspaceUUID, ProvisionUUID: p.UUID, SandboxUUID: sandbox, ProviderSandboxID: "unrecorded"}
	if ok, err := store.RetireOrphanedHarnessSandbox(ctx, creation); err != nil || ok {
		t.Fatalf("live sandbox retired: %t %v", ok, err)
	}
	if err := store.RecordHarnessSandboxCreation(ctx, p, uuid.NewString(), sandbox, "wrong"); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("foreign worker = %v", err)
	}
	execClaimTest(t, ctx, database, `UPDATE harness_sandbox_provisions SET lease_expires_at=NOW()-INTERVAL '1 minute' WHERE uuid=$1`, p.UUID)
	if err := store.RecordHarnessSandboxCreation(ctx, p, worker, sandbox, creation.ProviderSandboxID); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("expired write = %v", err)
	}
	if ok, err := store.RenewHarnessSandboxProvisionLease(ctx, p.UUID, p.Generation, p.Attempt, worker, time.Minute); err != nil || ok {
		t.Fatalf("expired lease renewed = %t %v", ok, err)
	}
	failure, err := store.ScheduleHarnessSandboxProvisionRetryOrFail(ctx, p.UUID, p.SessionUUID, p.CodeSessionUUID, p.Generation, p.Attempt, worker, false, 0, 0, "late")
	if err != nil || failure.Outcome != HarnessSandboxProvisionOutcomeIgnored {
		t.Fatalf("expired failure = %+v %v", failure, err)
	}
	recovered, err := store.RecoverExpiredHarnessSandboxProvisions(ctx, 16, time.Second, 30*time.Second)
	if err != nil || len(recovered) != 1 || recovered[0].Outcome != HarnessSandboxProvisionOutcomeRetryScheduled || recovered[0].StaleProviderID != "" {
		t.Fatalf("recovery = %+v %v", recovered, err)
	}
	foreign := creation
	foreign.WorkspaceUUID = uuid.NewString()
	if ok, err := store.RetireOrphanedHarnessSandbox(ctx, foreign); err != nil || ok {
		t.Fatalf("foreign sandbox retired: %t %v", ok, err)
	}
	for range 2 {
		if ok, err := store.RetireOrphanedHarnessSandbox(ctx, creation); err != nil || !ok {
			t.Fatalf("lost provider ID cleanup = %t %v", ok, err)
		}
	}
	if err := store.RecordHarnessSandboxCreation(ctx, p, worker, sandbox, creation.ProviderSandboxID); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("late write = %v", err)
	}
}

func TestHarnessSandboxProvisionDeletedBeforeRecordPostgres(t *testing.T) {
	ctx := t.Context()
	store, claimed, _, _, sandbox, _ := boundProvisionForTest(t)
	p := claimed.Provision
	if _, err := store.AppendSessionUserEvents(ctx, p.WorkspaceUUID, harnessControlSessionID, []SessionEvent{newHarnessInterruptTestEvent(nil)}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.DeleteSession(ctx, p.WorkspaceUUID, harnessControlSessionID); err != nil {
		t.Fatal(err)
	}
	c := HarnessSandboxCreation{WorkspaceUUID: p.WorkspaceUUID, SandboxUUID: sandbox, ProvisionUUID: p.UUID, ProviderSandboxID: "late-after-delete"}
	if ok, err := store.RetireOrphanedHarnessSandbox(ctx, c); err != nil || !ok {
		t.Fatalf("lost cleanup after delete = %t %v", ok, err)
	}
}

func TestHarnessSandboxProvisionParkCompleteAndDispatchAttemptPostgres(t *testing.T) {
	ctx := t.Context()
	store, claimed, item, worker1, sbxUUID, _ := boundProvisionForTest(t)
	p := claimed.Provision
	if err := store.RecordHarnessSandboxCreation(ctx, p, worker1, sbxUUID, "e2b-sbx-1"); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordHarnessSandboxCreation(ctx, p, worker1, sbxUUID, "changed"); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("provider id overwrite = %v", err)
	}
	if ok, _, err := store.CompleteHarnessSandboxProvision(ctx, p.UUID, p.SessionUUID, p.CodeSessionUUID, p.WorkspaceUUID, 1, 0, worker1, sbxUUID, "changed"); err != nil || ok {
		t.Fatalf("mismatched completion = %t %v", ok, err)
	}
	completed, released, err := store.CompleteHarnessSandboxProvision(ctx, claimed.Provision.UUID, claimed.Provision.SessionUUID, claimed.Provision.CodeSessionUUID, p.WorkspaceUUID, 1, 0, worker1, sbxUUID, "e2b-sbx-1")
	if err != nil || !completed || released != 1 {
		t.Fatalf("complete = (completed=%t, released=%d, err=%v)", completed, released, err)
	}

	if ok, err := store.RetireOrphanedHarnessSandbox(ctx, HarnessSandboxCreation{WorkspaceUUID: p.WorkspaceUUID, SandboxUUID: sbxUUID, ProvisionUUID: p.UUID, ProviderSandboxID: "e2b-sbx-1"}); err != nil || ok {
		t.Fatalf("running sandbox retired = %t %v", ok, err)
	}
	if err := store.MarkHarnessToolExecutionPublished(ctx, item.Turn, item.ToolUUID, 0); err != nil {
		t.Fatal(err)
	}
	replayed, err := store.ListDispatchableHarnessToolExecutions(ctx, 16)
	if err != nil || len(replayed) != 1 || replayed[0].DispatchAttempt != 1 {
		t.Fatalf("replayed dispatchable = (%+v, %v), want 1 with attempt=1", replayed, err)
	}
	staleInspect, err := store.InspectHarnessToolExecution(ctx, item.Turn, item.ToolUUID, 0)
	if err != nil || staleInspect.Status != HarnessToolExecutionIgnored {
		t.Fatalf("stale attempt 0 inspection = (%+v, %v), want ignored", staleInspect, err)
	}

	parkAfterReady, err := store.ParkHarnessToolWaitingSandbox(ctx, item.Turn, item.ToolUUID, 1, p.CodeSessionUUID, 4*time.Minute, 3)
	if err != nil || parkAfterReady.Outcome != HarnessSandboxParkSandboxReady {
		t.Fatalf("park after sandbox running = (%+v, %v), want sandbox_ready", parkAfterReady, err)
	}
}

func TestHarnessSandboxProvisionRetireStaleCASAndMultiGenerationIsolationPostgres(t *testing.T) {
	ctx, database, store, claim := newHarnessControlTurn(t)
	completeHarnessControlModel(t, store, claim, HarnessTool{
		CallID: "toolu_gen_1", Name: "Bash", Arguments: json.RawMessage(`{"command":"echo g1"}`),
	})
	items, err := store.ListDispatchableHarnessToolExecutions(ctx, 16)
	if err != nil || len(items) != 1 {
		t.Fatalf("dispatchable = (%+v, %v)", items, err)
	}
	item1 := items[0]

	park1, err := store.ParkHarnessToolWaitingSandbox(ctx, item1.Turn, item1.ToolUUID, 0, claim.CodeSession.UUID, 4*time.Minute, 3)
	if err != nil || park1.Outcome != HarnessSandboxParkParked {
		t.Fatalf("park1 = (%+v, %v)", park1, err)
	}
	worker1 := uuid.NewString()
	claim1, err := store.ClaimHarnessSandboxProvision(ctx, park1.Provision.SessionUUID, park1.Provision.CodeSessionUUID, 1, 0, worker1, 30*time.Second)
	if err != nil || claim1.Outcome != HarnessSandboxProvisionClaimClaimed {
		t.Fatalf("claim1 = (%+v, %v)", claim1, err)
	}
	sbx1UUID := uuid.NewString()
	if _, bound, err := store.BindCreatingSandboxToProvision(ctx, claim1.Provision.UUID, claim1.Provision.SessionUUID, claim1.Provision.CodeSessionUUID, 1, 0, worker1, EnvironmentSandbox{
		UUID: sbx1UUID, ExternalID: "envsbx_g1",
		OrganizationUUID: claim.CodeSession.OrganizationUUID, WorkspaceUUID: claim.CodeSession.WorkspaceUUID,
		EnvironmentUUID: claim.CodeSession.EnvironmentUUID, EnvironmentExternalID: claim.CodeSession.EnvironmentExternalID,
		Provider: "e2b", Template: "managed-agent-sandbox", State: "creating", Metadata: json.RawMessage(`{}`), CreatedAt: time.Now().UTC(),
	}); err != nil || !bound {
		t.Fatalf("bind sbx1: bound=%t err=%v", bound, err)
	}

	if _, retired, err := store.RetireStaleCreatingSandbox(ctx, claim.CodeSession.WorkspaceUUID, sbx1UUID, "attempt 0 retired"); err != nil || !retired {
		t.Fatalf("retire creating sandbox = (%t, %v)", retired, err)
	}

	if err := store.RecordHarnessSandboxCreation(ctx, claim1.Provision, worker1, sbx1UUID, "e2b-late"); !errors.Is(err, ErrInvalidState) {
		t.Fatalf("retired sandbox resurrected = %v", err)
	}
	lateCompleted, _, err := store.CompleteHarnessSandboxProvision(ctx, claim1.Provision.UUID, claim1.Provision.SessionUUID, claim1.Provision.CodeSessionUUID, claim.CodeSession.WorkspaceUUID, 1, 0, worker1, sbx1UUID, "e2b-late")
	if err != nil || lateCompleted {
		t.Fatalf("late old worker overwrote retired sandbox: completed=%t err=%v", lateCompleted, err)
	}

	fail1, err := store.ScheduleHarnessSandboxProvisionRetryOrFail(ctx, claim1.Provision.UUID, claim1.Provision.SessionUUID, claim1.Provision.CodeSessionUUID, 1, 0, worker1, false, 2*time.Second, 30*time.Second, "bad pkg gen 1")
	if err != nil || fail1.Outcome != HarnessSandboxProvisionOutcomeFailed {
		t.Fatalf("fail1 = (%+v, %v)", fail1, err)
	}

	tool2UUID := uuid.NewString()
	execClaimTest(t, ctx, database, `
		INSERT INTO harness_tool_calls (
			uuid, session_uuid, thread_uuid, execution_turn_uuid, turn_uuid, message_id,
			call_index, call_id, tool_name, arguments, approval_required, pool, dispatch_state
		) VALUES ($1, $2, $3, $4, $4, 'msg_gen2', 1, 'toolu_gen_2', 'Bash', '{"command":"echo g2"}', false, 'sandbox', 'queued')`,
		tool2UUID, item1.Turn.SessionUUID, item1.Turn.ThreadUUID, item1.Turn.UUID,
	)
	park2, err := store.ParkHarnessToolWaitingSandbox(ctx, item1.Turn, tool2UUID, 0, claim.CodeSession.UUID, 4*time.Minute, 3)
	if err != nil || park2.Outcome != HarnessSandboxParkParked || park2.Provision.Generation != 2 {
		t.Fatalf("park2 = (%+v, %v), want generation 2", park2, err)
	}

	failedGen1Tools, err := store.ListFailedWaitingSandboxToolsForGeneration(ctx, item1.Turn.SessionUUID, 1, 16)
	if err != nil || len(failedGen1Tools) != 1 || failedGen1Tools[0].ToolUUID != item1.ToolUUID || failedGen1Tools[0].LastError != "bad pkg gen 1" {
		t.Fatalf("failedGen1Tools = (%+v, %v)", failedGen1Tools, err)
	}
	failedAllTools, err := store.ListFailedWaitingSandboxTools(ctx, 16)
	if err != nil || len(failedAllTools) != 1 || failedAllTools[0].ToolUUID != item1.ToolUUID {
		t.Fatalf("failedAllTools = (%+v, %v), gen 2 tool must not be settled as gen 1 failure", failedAllTools, err)
	}
}

func TestHarnessSandboxProvisionInterruptArchiveAndDeletePostgres(t *testing.T) {
	ctx, database, store, claim := newHarnessControlTurn(t)
	completeHarnessControlModel(t, store, claim, HarnessTool{
		CallID: "toolu_int_1", Name: "Bash", Arguments: json.RawMessage(`{"command":"sleep 1"}`),
	})
	items, err := store.ListDispatchableHarnessToolExecutions(ctx, 16)
	if err != nil || len(items) != 1 {
		t.Fatalf("dispatchable = (%+v, %v)", items, err)
	}
	item := items[0]
	park, err := store.ParkHarnessToolWaitingSandbox(ctx, item.Turn, item.ToolUUID, 0, claim.CodeSession.UUID, 4*time.Minute, 3)
	if err != nil || park.Outcome != HarnessSandboxParkParked {
		t.Fatalf("park = (%+v, %v)", park, err)
	}

	interrupt := newHarnessInterruptTestEvent(nil)
	if _, err := store.AppendSessionUserEvents(ctx, item.Turn.WorkspaceUUID, harnessControlSessionID, []SessionEvent{interrupt}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := database.QueryRowContext(ctx, `SELECT state FROM harness_sandbox_provisions WHERE uuid = $1`, park.Provision.UUID).Scan(&state); err != nil || state != HarnessSandboxProvisionCancelled {
		t.Fatalf("queued provision state after interrupt = (%q, %v), want cancelled", state, err)
	}

	if _, err := store.DeleteSession(ctx, item.Turn.WorkspaceUUID, harnessControlSessionID); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := database.QueryRowContext(ctx, `SELECT COUNT(*) FROM harness_sandbox_provisions WHERE session_uuid = $1`, item.Turn.SessionUUID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("provision count after DeleteSession = (%d, %v), want 0", count, err)
	}
}

func TestHarnessSandboxProvisionRecoveryGapPostgres(t *testing.T) {
	ctx := t.Context()
	store, first, item, _, sandbox, database := boundProvisionForTest(t)
	execClaimTest(t, ctx, database, `UPDATE harness_sandbox_provisions SET lease_expires_at=NOW()-INTERVAL '1 minute',deadline_at=NOW()+INTERVAL '1 second' WHERE uuid=$1`, first.Provision.UUID)
	expired, err := store.RecoverExpiredHarnessSandboxProvisions(ctx, 16, time.Second, 30*time.Second)
	if err != nil || len(expired) != 1 || expired[0].Outcome != HarnessSandboxProvisionOutcomeFailed {
		t.Fatalf("recovery %+v %v", expired, err)
	}
	park2, _ := parkNextGeneration(t, database, store, item, first.CodeSession.UUID, 3)
	w := uuid.NewString()
	second, err := store.ClaimHarnessSandboxProvision(ctx, park2.Provision.SessionUUID, park2.Provision.CodeSessionUUID, 2, 0, w, 30*time.Second)
	if err != nil || second.Outcome != HarnessSandboxProvisionClaimClaimed || second.Provision.SandboxUUID != nil {
		t.Fatalf("claim %+v %v", second, err)
	}
	got, bound, err := store.BindCreatingSandboxToProvision(ctx, second.Provision.UUID, second.Provision.SessionUUID, second.Provision.CodeSessionUUID, 2, 0, w, EnvironmentSandbox{
		UUID: uuid.NewString(), ExternalID: "envsbx_g2", OrganizationUUID: first.CodeSession.OrganizationUUID, WorkspaceUUID: first.CodeSession.WorkspaceUUID,
		EnvironmentUUID: first.CodeSession.EnvironmentUUID, EnvironmentExternalID: first.CodeSession.EnvironmentExternalID, Provider: "e2b", Template: "managed-agent-sandbox", State: "creating", Metadata: json.RawMessage(`{}`), CreatedAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	if !bound {
		t.Fatalf("generation 2 blocked: previous row=%t state=%s no provider ID=%t", got.UUID == sandbox, got.State, got.ProviderSandboxID == nil)
	}
}

func TestHarnessSandboxProvisionRecoveryKillPostgres(t *testing.T) {
	ctx := t.Context()
	store, first, _, worker, sandbox, database := boundProvisionForTest(t)
	if err := store.RecordHarnessSandboxCreation(ctx, first.Provision, worker, sandbox, "known"); err != nil {
		t.Fatal(err)
	}
	execClaimTest(t, ctx, database, `UPDATE harness_sandbox_provisions SET lease_expires_at=NOW()-INTERVAL '1 minute' WHERE uuid=$1`, first.Provision.UUID)
	recovered, err := store.RecoverExpiredHarnessSandboxProvisions(ctx, 16, time.Second, 30*time.Second)
	if err != nil || len(recovered) != 1 || recovered[0].StaleProviderID != "known" {
		t.Fatalf("cleanup %+v %v", recovered, err)
	}
}

func parkNextGeneration(t *testing.T, database *sql.DB, store *DB, item HarnessToolExecution, codeSessionUUID string, maxAttempts int) (HarnessSandboxParkResult, string) {
	t.Helper()
	ctx := t.Context()
	tool2UUID := uuid.NewString()
	execClaimTest(t, ctx, database, `
		INSERT INTO harness_tool_calls (
			uuid, session_uuid, thread_uuid, execution_turn_uuid, turn_uuid, message_id,
			call_index, call_id, tool_name, arguments, approval_required, pool, dispatch_state
		) VALUES ($1, $2, $3, $4, $4, 'msg_gen2', 1, 'toolu_gen_2', 'Bash', '{"command":"echo g2"}', false, 'sandbox', 'queued')`,
		tool2UUID, item.Turn.SessionUUID, item.Turn.ThreadUUID, item.Turn.UUID,
	)
	park2, err := store.ParkHarnessToolWaitingSandbox(ctx, item.Turn, tool2UUID, 0, codeSessionUUID, 4*time.Minute, maxAttempts)
	if err != nil || park2.Outcome != HarnessSandboxParkParked || park2.Provision.Generation != 2 {
		t.Fatalf("park2 = (%+v, %v), want generation 2", park2, err)
	}

	return park2, tool2UUID
}

func RunHarnessTraces(t *testing.T, model string, run func(*testing.T, []byte, []byte) error) {
	t.Helper()
	harnesstrace.Run(t, model, run)
}

type sandboxObservation struct {
	Attempt  int            `json:"attempt"`
	Phase    string         `json:"phase"`
	Lease    bool           `json:"lease"`
	Worker   bool           `json:"worker"`
	PG       map[int]string `json:"pg"`
	Requests []int          `json:"requests"`
	Replies  []int          `json:"replies"`
	Remote   []int          `json:"remote"`
	Tagged   []int          `json:"tagged"`
	Paused   []int          `json:"paused"`
	Cleanup  []int          `json:"cleanup"`
	Released []int          `json:"released"`
	Commits  int            `json:"commits"`
	Stale    bool           `json:"stale"`
	Failures int            `json:"failures"`
}

type sandboxActor struct {
	provision                 HarnessSandboxProvision
	worker, sandbox, provider string
	expired, recorded         bool
}

type sandboxReplay struct {
	t        *testing.T
	store    *DB
	database *sql.DB
	item     HarnessToolExecution
	current  HarnessSandboxProvision
	tools    []string
	actors   []*sandboxActor
	local    sandboxObservation
}

func TestHarnessTraceSandbox(t *testing.T) {
	RunHarnessTraces(t, "sandbox", func(t *testing.T, source, data []byte) error {
		r := sandboxReplay{t: t}
		return harnesstrace.Replay("sandbox", source, data, r.apply, r.observe)
	})
}

func withoutAttempt(ids []int, id int) []int {
	return slices.DeleteFunc(ids, func(n int) bool { return n == id })
}

func (r *sandboxReplay) apply(c harnesstrace.Command) error {
	ctx := r.t.Context()
	id := len(r.actors)
	s := &r.local
	switch c.Op {
	case "init":
		r.store, r.item, r.current, r.database = parkedProvisionForTest(r.t, 2)
		r.tools = []string{r.item.ToolUUID}
		*s = sandboxObservation{Requests: []int{}, Replies: []int{}, Remote: []int{}, Tagged: []int{}, Paused: []int{}, Cleanup: []int{}, Released: []int{}, Failures: 1}
	case "bindRow":
		attempt := id
		if r.current.Generation == 2 {
			attempt = 0
		}
		claim, w, sandbox, err := claimAndBindForTest(r.t, r.store, r.current, attempt)
		if err != nil {
			return err
		}
		r.actors = append(r.actors, &sandboxActor{provision: claim.Provision, worker: w, sandbox: sandbox, provider: fmt.Sprintf("provider-%d", id+1)})
		s.Worker = true
	case "sendCreate":
		s.Requests = append(s.Requests, id)
	case "crash":
		s.Worker = false
		s.Replies = withoutAttempt(s.Replies, id)
	case "expire":
		if id == 0 {
			return errors.New("no lease to expire")
		}
		execClaimTest(r.t, ctx, r.database, `UPDATE harness_sandbox_provisions SET lease_expires_at=NOW()-INTERVAL '1 minute' WHERE uuid=$1`, r.current.UUID)
		r.actors[id-1].expired = true
	case "recover":
		got, err := r.store.RecoverExpiredHarnessSandboxProvisions(ctx, 16, 0, 30*time.Second)
		if err != nil || len(got) != 1 {
			return fmt.Errorf("recovered %d: %v", len(got), err)
		}
		s.Worker = false
		r.current = got[0].Provision
		if got[0].StaleProviderID != "" {
			if got[0].StaleProviderID != r.actors[id-1].provider {
				return errors.New("wrong provider cleanup")
			}
			s.Cleanup = append(s.Cleanup, id)
		}
	case "nextGeneration":
		if s.Commits != 0 {
			return errors.New("unsupported ready rollover")
		}
		park, tool := parkNextGeneration(r.t, r.database, r.store, r.item, r.current.CodeSessionUUID, 1)
		r.current = park.Provision
		r.tools = append(r.tools, tool)
	default:
		return r.applyProvider(c)
	}
	return nil
}

func (r *sandboxReplay) applyProvider(c harnesstrace.Command) error {
	if len(c.Args) != 1 {
		return fmt.Errorf("unsupported command %s", c.Op)
	}
	id, err := strconv.Atoi(c.Args[0])
	if err != nil || id < 1 || id > len(r.actors) {
		return errors.New("unknown sandbox")
	}
	ctx := r.t.Context()
	a := r.actors[id-1]
	p, s := a.provision, &r.local
	switch c.Op {
	case "created":
		s.Requests = withoutAttempt(s.Requests, id)
		s.Remote = append(s.Remote, id)
		s.Tagged = append(s.Tagged, id)
		if s.Worker || id != len(r.actors) || p.Generation != r.current.Generation || p.Attempt < r.current.Attempt {
			s.Replies = append(s.Replies, id)
		}
	case "pause":
		s.Paused = append(s.Paused, id)
	case "record":
		err := r.store.RecordHarnessSandboxCreation(ctx, p, a.worker, a.sandbox, a.provider)
		if a.expired {
			if !errors.Is(err, ErrInvalidState) {
				return fmt.Errorf("expected fenced record, got %v", err)
			}
		} else if err != nil {
			return err
		} else {
			a.recorded = true
		}
		s.Replies = withoutAttempt(s.Replies, id)
	case "sweep":
		ok, err := r.store.RetireOrphanedHarnessSandbox(ctx, HarnessSandboxCreation{WorkspaceUUID: p.WorkspaceUUID, ProvisionUUID: p.UUID, SandboxUUID: a.sandbox, ProviderSandboxID: a.provider})
		if err != nil || !ok {
			return fmt.Errorf("sweep refused: %v", err)
		}
		s.Cleanup = append(s.Cleanup, id)
	case "cleanupFailed", "kill":
		if !slices.Contains(s.Cleanup, id) {
			return errors.New("unrequested cleanup")
		}
		s.Cleanup = withoutAttempt(s.Cleanup, id)
		if c.Op == "cleanupFailed" {
			s.Failures--
			return nil
		}
		s.Remote = withoutAttempt(s.Remote, id)
		s.Paused = withoutAttempt(s.Paused, id)
	case "complete":
		ok, count, err := r.store.CompleteHarnessSandboxProvision(ctx, p.UUID, p.SessionUUID, p.CodeSessionUUID, p.WorkspaceUUID, p.Generation, p.Attempt, a.worker, a.sandbox, a.provider)
		if err != nil || !ok || count != 1 {
			return fmt.Errorf("complete=%t released=%d: %v", ok, count, err)
		}
		s.Commits++
		s.Worker = false
	default:
		return errors.New("unsupported provider command")
	}
	return nil
}

func (r *sandboxReplay) observe() (sandboxObservation, error) {
	s := r.local
	ctx := r.t.Context()
	var generation, attempt int
	var worker, binding string
	err := r.database.QueryRowContext(ctx, `SELECT generation,attempt,state,coalesce(lease_expires_at>now(),false),coalesce(worker_uuid::text,''),coalesce(sandbox_uuid::text,'') FROM harness_sandbox_provisions WHERE uuid=$1`, r.current.UUID).Scan(&generation, &attempt, &s.Phase, &s.Lease, &worker, &binding)
	if err != nil {
		return s, err
	}
	if generation != len(r.tools) || attempt < 0 || attempt > 2-generation {
		return s, errors.New("invalid generation or attempt")
	}
	s.Attempt = 2*generation - 1 + attempt
	s.PG = map[int]string{1: "absent", 2: "absent", 3: "absent"}
	for i, a := range r.actors {
		if i+1 == s.Attempt && s.Phase == "running" && (worker != a.worker || binding != a.sandbox) {
			return s, errors.New("wrong lease or sandbox identity")
		}
		var state, provider string
		err = r.database.QueryRowContext(ctx, `SELECT state,coalesce(provider_sandbox_id,'') FROM environment_sandboxes WHERE uuid=$1`, a.sandbox).Scan(&state, &provider)
		if err != nil {
			return s, err
		}
		if (provider != "") != a.recorded || provider != "" && provider != a.provider {
			return s, errors.New("wrong provider binding")
		}
		if state == "creating" && provider != "" {
			state = "recorded"
		}
		if state == "failed" {
			state = "retired"
		}
		s.PG[i+1] = state
	}
	for i, tool := range r.tools {
		var dispatch string
		var n int
		if err := r.database.QueryRowContext(ctx, `SELECT dispatch_state,dispatch_attempt FROM harness_tool_calls WHERE uuid=$1`, tool).Scan(&dispatch, &n); err != nil {
			return s, err
		}
		if dispatch == "queued" && n == 1 {
			s.Released = append(s.Released, i+1)
		}
	}
	for _, ids := range [][]int{s.Requests, s.Replies, s.Remote, s.Tagged, s.Paused, s.Cleanup} {
		slices.Sort(ids)
	}
	return s, nil
}
