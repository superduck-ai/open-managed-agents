package harnessworker

import (
	"context"
	"github.com/superduck-ai/open-managed-agents/internal/db"
	"testing"
	"testing/synctest"
	"time"
)

func TestDeliveryBudgetSeparatesModelLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, stop := context.WithCancel(t.Context())
		defer stop()
		budget, cancel := newDeliveryBudget(parent, 120*time.Second)
		defer cancel()
		time.Sleep(113 * time.Second)
		model := budget.execution(db.HarnessModelTask)
		compact := budget.execution(db.HarnessCompactionTask)
		tool := budget.execution(db.HarnessToolTask)
		time.Sleep(130 * time.Second)
		synctest.Wait()
		if budget.Err() != context.DeadlineExceeded || tool.Err() != context.DeadlineExceeded || model.Err() != nil || compact.Err() != nil {
			t.Fatalf("budget=%v tool=%v model=%v compact=%v", budget.Err(), tool.Err(), model.Err(), compact.Err())
		}
		stop()
		if model.Err() != context.Canceled || compact.Err() != context.Canceled {
			t.Fatal("shutdown did not cancel in-flight requests")
		}
	})
}
