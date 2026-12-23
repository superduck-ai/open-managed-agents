package db

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/superduck-ai/yourbatis"
)

type tokenQueue struct {
	mu          sync.Mutex
	sessions    map[tokenSessionKey]*tokenSlot
	recovering  sync.Map
	cursor      atomic.Pointer[tokenCandidate]
	probeLocked atomic.Bool
}

type tokenSlot struct {
	active chan struct{}
	refs   int
}

func (q *tokenQueue) enter(ctx context.Context, key tokenSessionKey) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	q.mu.Lock()
	if q.sessions == nil {
		q.sessions = make(map[tokenSessionKey]*tokenSlot)
	}
	slot := q.sessions[key]
	if slot == nil {
		slot = &tokenSlot{active: make(chan struct{}, 1)}
		q.sessions[key] = slot
	}
	slot.refs++
	q.mu.Unlock()
	select {
	case slot.active <- struct{}{}:
		release := func() {
			<-slot.active
			q.drop(key, slot)
		}
		if err := ctx.Err(); err != nil {
			release()
			return nil, err
		}
		return release, nil
	case <-ctx.Done():
		q.drop(key, slot)
		return nil, ctx.Err()
	}
}

func (q *tokenQueue) drop(key tokenSessionKey, slot *tokenSlot) {
	q.mu.Lock()
	defer q.mu.Unlock()
	slot.refs--
	if slot.refs == 0 {
		delete(q.sessions, key)
	}
}

func (d *DB) tokenTransaction(ctx context.Context, key tokenSessionKey, run func(yourbatis.Executor) error) error {
	return d.tokenThreadTransaction(ctx, key, "", run)
}

func (d *DB) tokenThreadTransaction(ctx context.Context, key tokenSessionKey, threadUUID string, run func(yourbatis.Executor) error) error {
	qKey := key
	if threadUUID != "" {
		qKey.SessionID = key.SessionID + ":" + threadUUID
	}
	release, err := d.tokenQueue.enter(ctx, qKey)
	if err != nil {
		return err
	}
	defer release()
	return d.mapperDB.Transaction(ctx, run)
}
