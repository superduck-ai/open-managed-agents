package probe

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type Lease struct {
	LedgerArm         *db.HarnessLLMAttempt   `json:"-"`
	DirectDelivery    bool                    `json:"-"`
	LedgerReplay      *db.HarnessLedgerReplay `json:"-"`
	LedgerAttemptUUID string                  `json:"-"`
	Ref               db.HarnessTurnRef       `json:"Ref"`
	CodeSessionUUID   string                  `json:"CodeSessionUUID"`
	Epoch             int64                   `json:"Epoch"`
}

type Event struct {
	Setup          *pooltrace.Setup `json:"setup,omitempty"`
	Poll           *PollTimes       `json:"poll,omitempty"`
	CommitStart    *time.Time       `json:"commit_start,omitempty"`
	AckStart       *time.Time       `json:"ack_start,omitempty"`
	Route          string           `json:"route,omitempty"`
	ResumeKind     string           `json:"resume_kind,omitempty"`
	ToolUUID       string           `json:"tool_uuid,omitempty"`
	StreamSequence uint64           `json:"stream_sequence,omitempty"`
	SettledState   string           `json:"settled_state,omitempty"`
	WorkerPublish  bool             `json:"worker_publish,omitempty"`
	ClaimPhase     string           `json:"claim_phase,omitempty"`
	FixedMS        int64            `json:"fixed_ms,omitempty"`
	ReceivedAt     *time.Time       `json:"received_at,omitempty"`
	Failure        string           `json:"failure,omitempty"`
	RemainingMS    int64            `json:"remaining_lease_ms,omitempty"`
	DelayMS        int64            `json:"delay_ms,omitempty"`
	CandidateMS    int64            `json:"candidate_ms,omitempty"`
	Goroutines     int              `json:"Goroutines"`
	Point          string           `json:"Point"`
	PID            int              `json:"PID"`
	Lease          Lease            `json:"Lease"`
	Delivery       uint64           `json:"Delivery"`
	At             time.Time        `json:"At"`
}

func Candidate(remaining, normal time.Duration) time.Duration {
	if remaining <= 0 || remaining >= normal {
		return normal
	}
	return min(normal, remaining+50*time.Millisecond)
}

func DirectEnd(ref db.HarnessTurnRef, state string) {
	send(Event{Point: "direct-end", Route: "direct", SettledState: state, Lease: Lease{Ref: ref}})
}
func Delivery(msg jetstream.Msg, kind string, ref db.HarnessTurnRef, claim db.HarnessTurnClaim, err error, received time.Time, normal time.Duration) time.Duration {
	lease := claim.Lease
	lease.Ref = ref
	event := Event{Point: "claim", Route: "direct", ResumeKind: kind, Lease: Lease(lease), ReceivedAt: &received}
	if msg != nil {
		meta, e := msg.Metadata()
		if e != nil {
			return normal
		}
		if m, ok := msg.(*stormMessage); ok {
			times := m.times
			event.Poll = &times
		}
		event.Route = "global"
		event.StreamSequence = meta.Sequence.Stream
		event.Delivery = meta.NumDelivered
	}
	delay := normal
	switch {
	case errors.Is(err, db.ErrWorkerEpochMismatch):
		event.Point = "busy"
		event.Failure = "epoch_mismatch"
		var c *db.HarnessClaimConflict
		if errors.As(err, &c) {
			event.Failure = c.Reason
			event.RemainingMS = c.RemainingLease.Milliseconds()
			if c.RemainingLease > 0 {
				candidate := Candidate(c.RemainingLease, normal)
				event.FixedMS = normal.Milliseconds()
				event.CandidateMS = candidate.Milliseconds()
				if os.Getenv("BENCH_STRATEGY") == "lease-tail" {
					delay = candidate
				}
			}
		}
		event.DelayMS = delay.Milliseconds()
	case errors.Is(err, db.ErrNotFound):
		event.Point = "settled"
		event.Failure = "not_found"
	case errors.Is(err, db.ErrInvalidState):
		event.Point = "settled"
		event.Failure = "invalid_state"
	case err != nil:
		event.Point = "claim_error"
		event.Failure, event.ClaimPhase = claimFailure(err)
	case claim.RecoveryScheduled:
		event.Point = "settled"
		event.SettledState = "recovery_scheduled"
	case claim.Superseded:
		event.Point = "superseded"
	case claim.Lease.Epoch == 0:
		event.SettledState = claim.State
		event.Point = "settled"
	}
	send(event)
	return delay
}

func ToolPoint(point string, item db.HarnessToolExecution, state string) {
	send(Event{Point: point, ToolUUID: item.ToolUUID, Lease: Lease{Ref: item.Turn}, SettledState: state})
}

func Send(point string, lease db.HarnessTurnLease, delivery uint64) {
	send(Event{Point: point, Lease: Lease(lease), Delivery: delivery})
}
func DropReply(point string, lease db.HarnessTurnLease) bool {
	return send(Event{Point: point, Lease: Lease(lease)})
}
func send(event Event) bool { return post(event, 25*time.Second) }
func post(event Event, timeout time.Duration) bool {
	event.WorkerPublish = event.Point == "F01" && workerProcess()
	event.Goroutines = runtime.NumGoroutine()
	event.PID = os.Getpid()
	event.At = time.Now()
	data, err := json.Marshal(event)
	if err != nil {
		return false
	}
	client := http.Client{Timeout: timeout}
	res, err := client.Post(os.Getenv("BENCH_ENDPOINT")+"/probe", "application/json", bytes.NewReader(data))
	if err != nil {
		return false
	}
	res.Body.Close()
	return res.StatusCode == http.StatusAccepted
}

func LocalMCP(target *url.URL) http.RoundTripper {
	if target.Scheme != "http" || target.Hostname() != "127.0.0.1" || target.Port() == "" || target.String() != os.Getenv("BENCH_ENDPOINT")+"/mcp" {
		return nil
	}
	return &http.Transport{DisableKeepAlives: true}
}

type HandoffMessage struct {
	jetstream.Msg
	Lease db.HarnessTurnLease
}

func (m HandoffMessage) Nak() error {
	err := m.Msg.Nak()
	if err == nil {
		Send("immediate-nak", m.Lease, 0)
	}
	return err
}

func FixedShutdown() bool { return os.Getenv("BENCH_STRATEGY") == "fixed" }
