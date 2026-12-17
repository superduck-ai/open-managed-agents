package probe

import (
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/superduck-ai/open-managed-agents/cmd/harness-bench/pooltrace"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

type PollTimes struct {
	Capacity   time.Time `json:"capacity"`
	Fetch      time.Time `json:"fetch"`
	Received   time.Time `json:"received"`
	Reserved   time.Time `json:"reserved"`
	ClaimStart time.Time `json:"claim_start"`
	ClaimEnd   time.Time `json:"claim_end"`
}

type stormMessage struct {
	jetstream.Msg
	times PollTimes
}

func StormMessage(msg jetstream.Msg, capacity, fetch, received time.Time) jetstream.Msg {
	return &stormMessage{Msg: msg, times: PollTimes{Capacity: capacity, Fetch: fetch, Received: received}}
}

func ModelCommit(lease db.HarnessTurnLease, started time.Time, setup *pooltrace.Setup) {
	send(Event{Point: "model-commit", Setup: setup, Lease: Lease(lease), CommitStart: &started})
}

func ConfirmedAck(ref db.HarnessTurnRef, started time.Time) {
	send(Event{Point: "global-ack", Lease: Lease{Ref: ref}, AckStart: &started})
}
