package harnesslease

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
)

type SweeperOptions struct {
	Key       string
	LeaderKey string
	LeaderID  string
	LeaderTTL time.Duration
	IOTimeout time.Duration
	Logger    *slog.Logger
}

type Sweeper struct {
	client    *redis.Client
	key       string
	leaderKey string
	leaderID  string
	leaderTTL time.Duration
	ioTimeout time.Duration
	logger    *slog.Logger
	mu        sync.Mutex
	isLeader  bool
}

func NewSweeper(client *redis.Client, opts SweeperOptions) *Sweeper {
	key := opts.Key
	if key == "" {
		key = DefaultKey
	}
	leaderKey := opts.LeaderKey
	if leaderKey == "" {
		leaderKey = DefaultLeaderKey
	}
	leaderID := opts.LeaderID
	if leaderID == "" {
		leaderID = uuid.NewString()
	}
	leaderTTL := opts.LeaderTTL
	if leaderTTL <= 0 {
		leaderTTL = DefaultLeaderTTL
	}
	ioTimeout := opts.IOTimeout
	if ioTimeout <= 0 {
		ioTimeout = defaultIOTimeout
	}
	return &Sweeper{
		client:    client,
		key:       key,
		leaderKey: leaderKey,
		leaderID:  leaderID,
		leaderTTL: leaderTTL,
		ioTimeout: ioTimeout,
		logger:    logging.LoggerOrDefault(opts.Logger),
	}
}

func (s *Sweeper) AcquireOrRenewLeader(ctx context.Context) (bool, error) {
	if s == nil || s.client == nil {
		return false, ErrClientNil
	}
	opCtx, cancel := context.WithTimeout(ctx, s.ioTimeout)
	defer cancel()
	s.mu.Lock()
	held := s.isLeader
	s.mu.Unlock()
	if held {
		res, err := renewLeaderScript.Run(opCtx, s.client, []string{s.leaderKey}, s.leaderID, s.leaderTTL.Milliseconds()).Int64()
		if err != nil {
			s.setLeader(false)
			return false, err
		}
		if res == 1 {
			return true, nil
		}
		s.setLeader(false)
	}
	acquired, err := s.client.SetNX(opCtx, s.leaderKey, s.leaderID, s.leaderTTL).Result()
	if err != nil {
		s.setLeader(false)
		return false, err
	}
	s.setLeader(acquired)
	return acquired, nil
}

func (s *Sweeper) ReleaseLeader(ctx context.Context) {
	if s == nil || s.client == nil {
		return
	}
	s.mu.Lock()
	held := s.isLeader
	s.isLeader = false
	s.mu.Unlock()
	if !held {
		return
	}
	opCtx, cancel := context.WithTimeout(ctx, s.ioTimeout)
	defer cancel()
	if err := releaseLeaderScript.Run(opCtx, s.client, []string{s.leaderKey}, s.leaderID).Err(); err != nil {
		s.logger.WarnContext(opCtx, "release harness lease sweeper leader failed", "error", err)
	}
}

func (s *Sweeper) setLeader(held bool) {
	s.mu.Lock()
	s.isLeader = held
	s.mu.Unlock()
}

func (s *Sweeper) SweepExpired(ctx context.Context, limit int) ([]Spec, []string, error) {
	if s == nil || s.client == nil {
		return nil, nil, ErrClientNil
	}
	if limit <= 0 {
		limit = 64
	}
	opCtx, cancel := context.WithTimeout(ctx, s.ioTimeout)
	defer cancel()
	raw, err := sweepBatchScript.Run(opCtx, s.client, []string{s.key}, limit).StringSlice()
	if err != nil {
		return nil, nil, err
	}
	var valid []Spec
	var invalid []string
	for _, member := range raw {
		spec, parseErr := ParseMember(member)
		if parseErr != nil {
			invalid = append(invalid, member)
			continue
		}
		valid = append(valid, spec)
	}
	return valid, invalid, nil
}

func (s *Sweeper) Remove(ctx context.Context, member string) error {
	if s == nil || s.client == nil {
		return ErrClientNil
	}
	opCtx, cancel := context.WithTimeout(ctx, s.ioTimeout)
	defer cancel()
	return s.client.ZRem(opCtx, s.key, member).Err()
}

func (s *Sweeper) RemoveSpec(ctx context.Context, spec Spec) error {
	member, err := spec.EncodeMember()
	if err != nil {
		return err
	}
	return s.Remove(ctx, member)
}

func (s *Sweeper) CheckAlive(ctx context.Context, specs []Spec) (map[string]bool, error) {
	alive := make(map[string]bool, len(specs))
	if len(specs) == 0 {
		return alive, nil
	}
	if s == nil || s.client == nil {
		return nil, ErrClientNil
	}
	args := make([]any, 0, len(specs))
	keys := make([]string, 0, len(specs))
	for _, spec := range specs {
		member, err := spec.EncodeMember()
		if err != nil {
			return nil, err
		}
		args = append(args, member)
		keys = append(keys, member)
	}
	opCtx, cancel := context.WithTimeout(ctx, s.ioTimeout)
	defer cancel()
	raw, err := checkAliveScript.Run(opCtx, s.client, []string{s.key}, args...).Result()
	if err != nil {
		return nil, err
	}
	statuses, ok := raw.([]any)
	if !ok || len(statuses) != len(keys) {
		return nil, ErrInvalidMember
	}
	for i, key := range keys {
		flag, _ := statuses[i].(int64)
		alive[key] = flag == 1
	}
	return alive, nil
}
