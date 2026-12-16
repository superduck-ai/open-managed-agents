package harnessworker

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/nats-io/nats.go"
	"github.com/redis/go-redis/v9"
)

const (
	affinityRedisKeyPrefix       = "oma:harness:affinity:session:"
	defaultAffinityTTL           = 30 * time.Minute
	defaultAffinityOpTimeout     = 50 * time.Millisecond
	defaultAffinityWriteThrottle = 5 * time.Minute
	defaultDirectDispatchTimeout = 50 * time.Millisecond
	DefaultDirectFallbackGrace   = 2 * time.Second
	directDispatchSubjectPrefix  = "oma.harness.dispatch.v1."
	directRouteTurn              = "turn"
	directRouteResume            = "resume"
	directStatusAccepted         = "accepted"
	directStatusBusy             = "busy"
	directStatusDraining         = "draining"
	minPullExpiry                = time.Second
	minPullHeartbeat             = 500 * time.Millisecond
	defaultPullExpiry            = 5 * time.Second
	maxPullExpiry                = 5 * time.Second
	defaultPullHeartbeat         = 1500 * time.Millisecond
)

type AffinityEntry struct {
	WorkerID    string    `json:"worker_id"`
	Incarnation string    `json:"incarnation"`
	UpdatedAt   time.Time `json:"updated_at"`
}

type AffinityStore interface {
	Get(ctx context.Context, sessionUUID string) (AffinityEntry, bool, error)
	Set(ctx context.Context, sessionUUID string, entry AffinityEntry) error
}

type directDispatchResponse struct {
	Status string `json:"status"`
}

type RedisAffinityStore struct {
	client  *redis.Client
	ttl     time.Duration
	timeout time.Duration
}

func NewRedisAffinityStore(client *redis.Client) *RedisAffinityStore {
	if client == nil {
		return nil
	}
	return &RedisAffinityStore{
		client:  client,
		ttl:     defaultAffinityTTL,
		timeout: defaultAffinityOpTimeout,
	}
}

func affinityRedisKey(sessionUUID string) string {
	return affinityRedisKeyPrefix + sessionUUID
}

func (s *RedisAffinityStore) Get(ctx context.Context, sessionUUID string) (AffinityEntry, bool, error) {
	if s == nil || s.client == nil || sessionUUID == "" {
		return AffinityEntry{}, false, nil
	}
	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	raw, err := s.client.Get(opCtx, affinityRedisKey(sessionUUID)).Bytes()
	if errors.Is(err, redis.Nil) {
		return AffinityEntry{}, false, nil
	}
	if err != nil {
		return AffinityEntry{}, false, err
	}
	var entry AffinityEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		return AffinityEntry{}, false, err
	}
	if entry.WorkerID == "" || entry.Incarnation == "" {
		return AffinityEntry{}, false, nil
	}
	return entry, true, nil
}

func (s *RedisAffinityStore) Set(ctx context.Context, sessionUUID string, entry AffinityEntry) error {
	if s == nil || s.client == nil || sessionUUID == "" || entry.WorkerID == "" || entry.Incarnation == "" {
		return nil
	}
	raw, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	opCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	return s.client.Set(opCtx, affinityRedisKey(sessionUUID), raw, s.ttl).Err()
}

func sanitizeWorkerSubjectToken(raw string) string {
	if raw == "" {
		return "worker-" + uuid.NewString()
	}
	var b strings.Builder
	b.Grow(len(raw))
	for i := range len(raw) {
		ch := raw[i]
		valid := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') ||
			(ch >= '0' && ch <= '9') || ch == '-' || ch == '_'
		if valid {
			b.WriteByte(ch)
		} else {
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" {
		return "worker-" + uuid.NewString()
	}
	return out
}

func directDispatchSubject(workerID, incarnation, routeKind string) string {
	return directDispatchSubjectPrefix + sanitizeWorkerSubjectToken(workerID) + "." + incarnation + "." + routeKind
}

func directDispatchWildcardSubject(workerID, incarnation string) string {
	return directDispatchSubjectPrefix + sanitizeWorkerSubjectToken(workerID) + "." + incarnation + ".*"
}

func globalPullTimings(wait time.Duration) (time.Duration, time.Duration) {
	expiry := wait
	if expiry <= 0 {
		expiry = defaultPullExpiry
	}
	if expiry < minPullExpiry {
		expiry = minPullExpiry
	}
	if expiry > maxPullExpiry {
		expiry = maxPullExpiry
	}
	heartbeat := min(defaultPullHeartbeat, expiry/3)
	if heartbeat < minPullHeartbeat {
		heartbeat = minPullHeartbeat
	}
	return expiry, heartbeat
}

type affinityWriteCache struct {
	mu       sync.Mutex
	throttle time.Duration
	written  map[string]time.Time
}

func newAffinityWriteCache(throttle time.Duration) *affinityWriteCache {
	if throttle <= 0 {
		throttle = defaultAffinityWriteThrottle
	}
	return &affinityWriteCache{
		throttle: throttle,
		written:  make(map[string]time.Time),
	}
}

func (c *affinityWriteCache) shouldSkipDirectRefresh(sessionUUID string, now time.Time) bool {
	if c == nil || sessionUUID == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	last, ok := c.written[sessionUUID]
	return ok && now.Sub(last) < c.throttle
}

func (c *affinityWriteCache) markWritten(sessionUUID string, now time.Time) {
	if c == nil || sessionUUID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.written) >= 4096 {
		for k, ts := range c.written {
			if now.Sub(ts) >= c.throttle {
				delete(c.written, k)
			}
		}
	}
	c.written[sessionUUID] = now
}

func (q *Queue) tryDirectDispatch(ctx context.Context, sessionUUID string, isResume bool, payload []byte) bool {
	if q == nil || q.conn == nil || q.affinity == nil || !q.directDispatchEnabled || sessionUUID == "" {
		return false
	}
	entry, found, err := q.affinity.Get(ctx, sessionUUID)
	if err != nil || !found || entry.WorkerID == "" || entry.Incarnation == "" {
		return false
	}
	timeout := q.directTimeout
	if timeout <= 0 {
		timeout = defaultDirectDispatchTimeout
	}
	routeKind := directRouteTurn
	if isResume {
		routeKind = directRouteResume
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	reply, err := q.conn.RequestWithContext(reqCtx, directDispatchSubject(entry.WorkerID, entry.Incarnation, routeKind), payload)
	if err != nil {
		return false
	}
	var resp directDispatchResponse
	if err := json.Unmarshal(reply.Data, &resp); err != nil {
		return false
	}
	return resp.Status == directStatusAccepted
}

func respondDirectStatus(msg *nats.Msg, status string) {
	if msg == nil || msg.Reply == "" {
		return
	}
	raw, err := json.Marshal(directDispatchResponse{Status: status})
	if err != nil {
		return
	}
	_ = msg.Respond(raw)
}
