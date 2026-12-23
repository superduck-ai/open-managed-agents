package harnesslease

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/superduck-ai/open-managed-agents/internal/logging"
)

const (
	DefaultLeaderKeyPrefix        = "oma:harness:leader:"
	DefaultMaintenanceLeaderTTL   = 3 * time.Second
	DefaultTokenRecoveryLeaderTTL = 15 * time.Second

	RoleTurnOutbox        = "turn_outbox"
	RoleResumeOutbox      = "resume_outbox"
	RoleToolExecuteOutbox = "tool_execute_outbox"
	RoleToolMaintenance   = "tool_maintenance"
	RoleTokenRecovery     = "token_recovery"
)

var ErrInvalidLeaderRole = errors.New("invalid harness leader role")

type LeaderOptions struct {
	KeyPrefix string
	OwnerID   string
	TTL       time.Duration
	IOTimeout time.Duration
	Logger    *slog.Logger
}

type LeaderElector struct {
	client    *redis.Client
	keyPrefix string
	ownerID   string
	ttl       time.Duration
	ioTimeout time.Duration
	logger    *slog.Logger
}

func NewLeaderElector(client *redis.Client, opts LeaderOptions) *LeaderElector {
	keyPrefix := opts.KeyPrefix
	if keyPrefix == "" {
		keyPrefix = DefaultLeaderKeyPrefix
	}
	ownerID := opts.OwnerID
	if ownerID == "" {
		ownerID = uuid.NewString()
	}
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = DefaultMaintenanceLeaderTTL
	}
	ioTimeout := opts.IOTimeout
	if ioTimeout <= 0 {
		ioTimeout = defaultIOTimeout
	}
	return &LeaderElector{
		client:    client,
		keyPrefix: keyPrefix,
		ownerID:   ownerID,
		ttl:       ttl,
		ioTimeout: ioTimeout,
		logger:    logging.LoggerOrDefault(opts.Logger),
	}
}

func (e *LeaderElector) TryLead(ctx context.Context, role string) (bool, error) {
	if e == nil || e.client == nil {
		return true, nil
	}
	if role == "" {
		return false, ErrInvalidLeaderRole
	}
	ttlMs := max(e.ttl.Milliseconds(), int64(1))
	opCtx, cancel := context.WithTimeout(ctx, e.ioTimeout)
	defer cancel()
	res, err := tryLeadScript.Run(opCtx, e.client, []string{e.keyPrefix + role}, e.ownerID, ttlMs).Int64()
	if err != nil {
		return false, err
	}
	return res == 1, nil
}

func (e *LeaderElector) Release(ctx context.Context, role string) {
	if e == nil || e.client == nil || role == "" {
		return
	}
	opCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), e.ioTimeout)
	defer cancel()
	if err := releaseLeaderScript.Run(opCtx, e.client, []string{e.keyPrefix + role}, e.ownerID).Err(); err != nil {
		e.logger.WarnContext(opCtx, "release harness maintenance leader failed", "role", role, "error", err)
	}
}
