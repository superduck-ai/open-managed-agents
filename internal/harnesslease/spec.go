package harnesslease

import (
	"errors"
	"strings"
	"time"
)

const (
	DefaultKey            = "oma:harness:leases"
	DefaultLeaderKey      = "oma:harness:lease_sweeper"
	DefaultTTL            = 15 * time.Second
	DefaultRenewInterval  = 3 * time.Second
	DefaultSweepInterval  = 1 * time.Second
	DefaultLeaderTTL      = 5 * time.Second
	DefaultOrphanAge      = 2 * time.Minute
	DefaultOrphanInterval = 5 * time.Minute
	defaultIOTimeout      = 2 * time.Second
	memberSeparator       = "|"
)

var (
	ErrInvalidMember = errors.New("invalid harness lease member")
	ErrClientNil     = errors.New("redis client is required")
)

type Spec struct {
	WorkspaceUUID string
	SessionUUID   string
	ThreadUUID    string
	TurnUUID      string
	TokenHash     string
}

func (s Spec) normalized() Spec {
	if s.ThreadUUID == "" {
		s.ThreadUUID = s.SessionUUID
	}
	return s
}

func (s Spec) EncodeMember() (string, error) {
	s = s.normalized()
	parts := [5]string{s.WorkspaceUUID, s.SessionUUID, s.ThreadUUID, s.TurnUUID, s.TokenHash}
	for _, part := range parts {
		if part == "" || strings.Contains(part, memberSeparator) {
			return "", ErrInvalidMember
		}
	}
	return strings.Join(parts[:], memberSeparator), nil
}

func ParseMember(raw string) (Spec, error) {
	parts := strings.Split(raw, memberSeparator)
	if len(parts) != 5 {
		return Spec{}, ErrInvalidMember
	}
	for _, part := range parts {
		if part == "" {
			return Spec{}, ErrInvalidMember
		}
	}
	return Spec{
		WorkspaceUUID: parts[0],
		SessionUUID:   parts[1],
		ThreadUUID:    parts[2],
		TurnUUID:      parts[3],
		TokenHash:     parts[4],
	}, nil
}
