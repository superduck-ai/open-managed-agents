package probe

import (
	"context"
	"errors"
	"net/http"
	"os"
	"time"

	"github.com/superduck-ai/open-managed-agents/internal/cloudharness"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

func ArmFence(store *db.DB, claim db.HarnessTurnClaim) {
	if claim.Lease.Epoch != 1 || os.Getenv("BENCH_PARTITION") != "1" {
		return
	}
	go func() {
		client := http.Client{Timeout: 150 * time.Second}
		resp, err := client.Get(os.Getenv("BENCH_ENDPOINT") + "/fence/" + claim.Lease.Ref.SessionUUID)
		if err != nil {
			return
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			return
		}
		testStaleWrites(store, claim)
	}()
}

func testStaleWrites(store *db.DB, claim db.HarnessTurnClaim) {
	lease := claim.Lease
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	result := func(action string, err error) {
		if errors.Is(err, db.ErrWorkerEpochMismatch) {
			Send("fenced-"+action, lease, 0)
			return
		}
		if err == nil {
			Send("accepted-"+action, lease, 0)
			return
		}
		Send("error-"+action, lease, 0)
	}
	result("renew", store.RenewHarnessTurn(ctx, lease, time.Now().Add(30*time.Second)))
	completion := db.HarnessModelCompletion{Message: cloudharness.AssistantMessage{Text: "stale-writer"}}
	_, err := store.RecordHarnessModelEvents(ctx, lease, claim.CodeSession, db.HarnessModelEnd, nil, &completion)
	result("commit", err)
	result("release", store.ReleaseHarnessTurn(ctx, lease))
}

func PartitionRenewal(lease db.HarnessTurnLease, err error) {
	if lease.Epoch != 1 || os.Getenv("BENCH_PARTITION") != "1" {
		return
	}
	if err != nil {
		Send("partition-renew-failed", lease, 0)
		return
	}
	Send("partition-renew-ok", lease, 0)
}

func HoldDirect(store *db.DB, claim db.HarnessTurnClaim) {
	if post(Event{Point: "direct-held", Lease: Lease(claim.Lease)}, 100*time.Second) {
		testStaleWrites(store, claim)
	}
}
