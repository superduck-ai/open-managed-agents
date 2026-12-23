package harnesslease

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
)

type TrackerOptions struct {
	Key           string
	TTL           time.Duration
	RenewInterval time.Duration
	IOTimeout     time.Duration
	Logger        *slog.Logger
}

type Tracker struct {
	client        *redis.Client
	key           string
	ttl           time.Duration
	renewInterval time.Duration
	ioTimeout     time.Duration
	maxFailures   int
	logger        *slog.Logger
	mu            sync.Mutex
	entries       map[string]*trackedLease
}

type trackedLease struct {
	member            string
	cancel            context.CancelFunc
	consecutiveErrors int
}

type Handle struct {
	tracker *Tracker
	member  string
	ctx     context.Context
	cancel  context.CancelFunc
	once    sync.Once
}

func NewTracker(client *redis.Client, opts TrackerOptions) *Tracker {
	key := opts.Key
	if key == "" {
		key = DefaultKey
	}
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	renewInterval := opts.RenewInterval
	if renewInterval <= 0 {
		renewInterval = DefaultRenewInterval
	}
	ioTimeout := opts.IOTimeout
	if ioTimeout <= 0 {
		ioTimeout = defaultIOTimeout
	}
	maxFailures := max(2, int(ttl/renewInterval)-1)
	return &Tracker{
		client:        client,
		key:           key,
		ttl:           ttl,
		renewInterval: renewInterval,
		ioTimeout:     ioTimeout,
		maxFailures:   maxFailures,
		logger:        logging.LoggerOrDefault(opts.Logger),
		entries:       make(map[string]*trackedLease),
	}
}

func (t *Tracker) Acquire(ctx context.Context, spec Spec) (*Handle, error) {
	if t == nil || t.client == nil {
		return nil, ErrClientNil
	}
	member, err := spec.EncodeMember()
	if err != nil {
		return nil, err
	}
	writeCtx, cancel := context.WithTimeout(ctx, t.ioTimeout)
	defer cancel()
	if err := acquireScript.Run(writeCtx, t.client, []string{t.key}, t.ttl.Milliseconds(), member).Err(); err != nil {
		return nil, err
	}
	leaseCtx, leaseCancel := context.WithCancel(context.Background())
	t.mu.Lock()
	t.entries[member] = &trackedLease{
		member: member,
		cancel: leaseCancel,
	}
	t.mu.Unlock()
	return &Handle{
		tracker: t,
		member:  member,
		ctx:     leaseCtx,
		cancel:  leaseCancel,
	}, nil
}

func (h *Handle) Context() context.Context {
	if h == nil {
		return context.Background()
	}
	return h.ctx
}

func (h *Handle) Release() {
	if h == nil {
		return
	}
	h.once.Do(func() {
		h.tracker.removeEntry(h.member)
		h.cancel()
		removeCtx, cancel := context.WithTimeout(context.Background(), h.tracker.ioTimeout)
		defer cancel()
		if err := h.tracker.client.ZRem(removeCtx, h.tracker.key, h.member).Err(); err != nil {
			h.tracker.logger.WarnContext(removeCtx, "remove harness redis lease failed", "error", err)
		}
	})
}

func (t *Tracker) Run(ctx context.Context) {
	if t == nil || t.client == nil {
		return
	}
	ticker := time.NewTicker(t.renewInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			t.renewOnce(ctx)
		}
	}
}

func (t *Tracker) renewOnce(ctx context.Context) {
	members := t.snapshotMembers()
	if len(members) == 0 {
		return
	}
	args := make([]any, 0, len(members)+1)
	args = append(args, t.ttl.Milliseconds())
	for _, member := range members {
		args = append(args, member)
	}
	renewCtx, cancel := context.WithTimeout(ctx, t.ioTimeout)
	defer cancel()
	raw, err := renewBatchScript.Run(renewCtx, t.client, []string{t.key}, args...).Result()
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		t.recordRenewError(ctx, members, err)
		return
	}
	statuses, ok := raw.([]any)
	if !ok || len(statuses) != len(members) {
		t.recordRenewError(ctx, members, ErrInvalidMember)
		return
	}
	t.applyRenewResults(ctx, members, statuses)
}

func (t *Tracker) snapshotMembers() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.entries) == 0 {
		return nil
	}
	members := make([]string, 0, len(t.entries))
	for member := range t.entries {
		members = append(members, member)
	}
	return members
}

func (t *Tracker) removeEntry(member string) {
	t.mu.Lock()
	delete(t.entries, member)
	t.mu.Unlock()
}

func (t *Tracker) recordRenewError(ctx context.Context, members []string, err error) {
	var expired []context.CancelFunc
	t.mu.Lock()
	for _, member := range members {
		entry, ok := t.entries[member]
		if !ok {
			continue
		}
		entry.consecutiveErrors++
		if entry.consecutiveErrors >= t.maxFailures {
			delete(t.entries, member)
			expired = append(expired, entry.cancel)
		}
	}
	t.mu.Unlock()
	if len(expired) > 0 {
		t.logger.WarnContext(ctx, "harness redis lease renewal exhausted", "count", len(expired), "error", err)
		for _, cancel := range expired {
			cancel()
		}
		return
	}
	t.logger.WarnContext(ctx, "harness redis lease renewal failed", "count", len(members), "error", err)
}

func (t *Tracker) applyRenewResults(ctx context.Context, members []string, statuses []any) {
	var evicted []context.CancelFunc
	t.mu.Lock()
	for i, member := range members {
		entry, ok := t.entries[member]
		if !ok {
			continue
		}
		alive, _ := statuses[i].(int64)
		if alive == 1 {
			entry.consecutiveErrors = 0
			continue
		}
		delete(t.entries, member)
		evicted = append(evicted, entry.cancel)
	}
	t.mu.Unlock()
	if len(evicted) > 0 {
		t.logger.InfoContext(ctx, "harness redis lease evicted", "count", len(evicted))
		for _, cancel := range evicted {
			cancel()
		}
	}
}
