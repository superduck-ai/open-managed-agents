package identities

import (
	"context"
	"sync"
	"time"

	"github.com/hashicorp/golang-lru/v2/simplelru"
	"github.com/superduck-ai/open-managed-agents/internal/db"
)

const maxActorNameLookups = 8

type actorNameLookups struct {
	resolve func(context.Context, Ingress) string
	mu      sync.Mutex
	active  int
	retryAt *simplelru.LRU[string, time.Time]
}

func newActorNameLookups() actorNameLookups {
	retryAt, err := simplelru.NewLRU[string, time.Time](1024, nil)
	if err != nil {
		panic(err)
	}
	return actorNameLookups{retryAt: retryAt}
}

func (s *Service) UseActorNameResolver(resolve func(context.Context, Ingress) string) {
	s.actorNames.resolve = resolve
}

func (s *Service) scheduleActorName(in Ingress, identity db.IdentityRecord) {
	lookups := &s.actorNames
	needsLookup := in.DisplayName == "" || in.DisplayName == in.ActorID
	if needsLookup && lookups.resolve == nil {
		return
	}
	lookups.mu.Lock()
	defer lookups.mu.Unlock()
	if lookups.active >= maxActorNameLookups {
		return
	}
	if needsLookup {
		now := time.Now()
		if retryAt, ok := lookups.retryAt.Get(identity.UUID); ok && now.Before(retryAt) {
			return
		}
		lookups.retryAt.Add(identity.UUID, now.Add(time.Minute))
	}
	lookups.active++
	go s.fillActorName(in, identity, needsLookup)
}

func (s *Service) fillActorName(in Ingress, identity db.IdentityRecord, needsLookup bool) {
	defer func() {
		s.actorNames.mu.Lock()
		s.actorNames.active--
		s.actorNames.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	name := in.DisplayName
	if needsLookup {
		name = s.actorNames.resolve(ctx, in)
	}
	if name == "" || name == in.ActorID {
		return
	}
	if _, err := s.store.FillPersonalIdentityName(ctx, in.WorkspaceUUID, identity.UUID, in.ActorID, name); err != nil {
		s.logger.WarnContext(ctx, "更新渠道个人身份名称失败", "identity_id", identity.ExternalID, "error", err)
	}
}
