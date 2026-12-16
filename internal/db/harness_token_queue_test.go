package db

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
)

func TestTokenQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var queue tokenQueue
		hot := tokenSessionKey{WorkspaceUUID: "workspace", SessionID: "session"}
		take := func(key tokenSessionKey) func() {
			t.Helper()
			release, err := queue.enter(t.Context(), key)
			if err != nil {
				t.Fatal(err)
			}
			return release
		}
		unlock := take(hot)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		canceled := make(chan error, 1)
		go func() { _, err := queue.enter(ctx, hot); canceled <- err }()
		synctest.Wait()
		cancel()
		if err := <-canceled; !errors.Is(err, context.Canceled) {
			t.Fatalf("waiter returned %v", err)
		}
		if _, err := queue.enter(ctx, hot); !errors.Is(err, context.Canceled) {
			t.Fatalf("pre-canceled: %v", err)
		}
		next := make(chan func(), 1)
		go func() { release, _ := queue.enter(t.Context(), hot); next <- release }()
		synctest.Wait()
		if len(next) != 0 || queue.sessions[hot].refs != 2 {
			t.Fatal("waiter bypassed the active session or leaked a reference")
		}
		take(tokenSessionKey{WorkspaceUUID: "other", SessionID: "session"})()
		take(tokenSessionKey{WorkspaceUUID: "workspace", SessionID: "other"})()
		unlock()
		release := <-next
		release()
		if len(queue.sessions) != 0 {
			t.Fatal("idle sessions retained")
		}
	})
}

func TestTokenRecoveryReservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &DB{}
		key := tokenSessionKey{WorkspaceUUID: "workspace", SessionID: "hot"}
		release, err := store.tokenQueue.enter(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		for range 2 {
			ctx, cancel := context.WithCancel(t.Context())
			result := make(chan error, 1)
			go func() {
				_, err := store.recoverTokenSession(ctx, key, tokenRecoveryBatch)
				result <- err
			}()
			synctest.Wait()
			if store.tokenQueue.sessions[key].refs != 2 {
				cancel()
				t.Fatal("recovery did not reserve a slot")
			}
			if result, err := store.recoverTokenSession(t.Context(), key, tokenRecoveryBatch); err != nil || !result.Busy || result.Settled != 0 {
				cancel()
				t.Fatalf("duplicate reported %d settlements: %v", result.Settled, err)
			}
			cancel()
			if err := <-result; !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled recovery: %v", err)
			}
		}
	})
}
