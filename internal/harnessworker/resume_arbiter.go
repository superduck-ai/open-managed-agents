package harnessworker

import (
	"context"
	"sync"
	"time"
)

const (
	interactiveHotWindow      = 100 * time.Millisecond
	minInteractiveBeforeFloor = 4
	maxInteractiveGrantStreak = 64
)

type resumeWaitWake uint8

const (
	wakeGranted resumeWaitWake = iota + 1
	wakeTurnstile
)

type resumeQuotaWaiter struct {
	ch          chan resumeWaitWake
	interactive bool
	peek        bool
	dispatched  bool
}

type resumeQuotaArbiter struct {
	slots                chan struct{}
	mu                   sync.Mutex
	turnstileBusy        bool
	turnstileInteractive bool
	turnstilePeek        bool
	activeInteractive    int
	activeRecovery       int
	highStreak           int
	lastInteractiveAt    time.Time
	cooldownTimer        *time.Timer
	highWaiters          []*resumeQuotaWaiter
	lowWaiters           []*resumeQuotaWaiter
}

func newResumeQuotaArbiter(slots chan struct{}) *resumeQuotaArbiter {
	if slots == nil {
		return nil
	}
	return &resumeQuotaArbiter{slots: slots}
}

func (a *resumeQuotaArbiter) interactiveHotLocked(now time.Time) bool {
	if a.activeInteractive > 0 || len(a.highWaiters) > 0 || (a.turnstileBusy && a.turnstileInteractive) {
		return true
	}
	return !a.lastInteractiveAt.IsZero() && now.Sub(a.lastInteractiveAt) < interactiveHotWindow
}

func (a *resumeQuotaArbiter) recoveryCapLocked(now time.Time) int {
	if a.interactiveHotLocked(now) {
		return max(1, cap(a.slots)/4)
	}
	return cap(a.slots)
}

func (a *resumeQuotaArbiter) recoveryFloor() int {
	return max(1, cap(a.slots)/5)
}

func (a *resumeQuotaArbiter) lowEligibleLocked(now time.Time) bool {
	return a.activeRecovery < a.recoveryCapLocked(now)
}

func (a *resumeQuotaArbiter) armCooldownLocked(now time.Time) {
	if len(a.lowWaiters) == 0 || a.activeInteractive > 0 || len(a.highWaiters) > 0 || (a.turnstileBusy && a.turnstileInteractive) {
		return
	}
	if a.lastInteractiveAt.IsZero() {
		return
	}
	remaining := interactiveHotWindow - now.Sub(a.lastInteractiveAt)
	if remaining <= 0 {
		return
	}
	if a.cooldownTimer != nil {
		a.cooldownTimer.Reset(remaining)
		return
	}
	a.cooldownTimer = time.AfterFunc(remaining, a.onCooldown)
}

func (a *resumeQuotaArbiter) onCooldown() {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	a.drainAvailableToWaitersLocked(now)
	a.promoteNextTurnstileLocked(now)
	a.armCooldownLocked(now)
}

func (a *resumeQuotaArbiter) shouldGrantInteractiveLocked(now time.Time, hasLow bool) bool {
	if !hasLow || !a.lowEligibleLocked(now) {
		return true
	}
	if a.highStreak >= maxInteractiveGrantStreak {
		return false
	}
	if a.activeRecovery < a.recoveryFloor() && a.highStreak >= minInteractiveBeforeFloor {
		return false
	}
	return true
}

func (a *resumeQuotaArbiter) recordAcquireLocked(now time.Time, interactive, contended bool) {
	if interactive {
		a.activeInteractive++
		a.lastInteractiveAt = now
		if contended && (len(a.lowWaiters) > 0 || (a.turnstileBusy && !a.turnstileInteractive)) {
			a.highStreak++
		} else if len(a.lowWaiters) == 0 && (!a.turnstileBusy || a.turnstileInteractive) {
			a.highStreak = 0
		}
		return
	}
	a.activeRecovery++
	a.highStreak = 0
}

func (a *resumeQuotaArbiter) tryAcquire(interactive bool) bool {
	if a == nil {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if interactive {
		a.lastInteractiveAt = now
		if a.turnstileBusy || len(a.highWaiters) > 0 {
			return false
		}
		if len(a.lowWaiters) > 0 && !a.shouldGrantInteractiveLocked(now, true) {
			return false
		}
	} else {
		if !a.lowEligibleLocked(now) || a.turnstileBusy || len(a.highWaiters) > 0 || len(a.lowWaiters) > 0 {
			return false
		}
	}
	select {
	case a.slots <- struct{}{}:
		a.recordAcquireLocked(now, interactive, len(a.lowWaiters) > 0)
		return true
	default:
		return false
	}
}

func (a *resumeQuotaArbiter) acquire(ctx context.Context, interactive, peek bool) bool {
	if a == nil {
		return ctx.Err() == nil
	}
	a.mu.Lock()
	now := time.Now()
	if interactive {
		a.lastInteractiveAt = now
	}
	canDirect := !a.turnstileBusy && len(a.highWaiters) == 0 &&
		((interactive && (len(a.lowWaiters) == 0 || a.shouldGrantInteractiveLocked(now, true))) ||
			(!interactive && len(a.lowWaiters) == 0 && a.lowEligibleLocked(now)))
	if canDirect {
		select {
		case a.slots <- struct{}{}:
			if peek {
				a.handOffOrFreeTokenLocked(now)
			} else {
				a.recordAcquireLocked(now, interactive, len(a.lowWaiters) > 0)
			}
			a.mu.Unlock()
			return ctx.Err() == nil
		default:
		}
	}
	canTurnstile := !a.turnstileBusy && (interactive || (len(a.highWaiters) == 0 && a.lowEligibleLocked(now)))
	if canTurnstile {
		a.turnstileBusy = true
		a.turnstileInteractive = interactive
		a.turnstilePeek = peek
		a.mu.Unlock()
		return a.waitAtTurnstile(ctx, interactive, peek)
	}
	waiter := &resumeQuotaWaiter{
		ch:          make(chan resumeWaitWake, 1),
		interactive: interactive,
		peek:        peek,
	}
	if interactive {
		a.highWaiters = append(a.highWaiters, waiter)
	} else {
		a.lowWaiters = append(a.lowWaiters, waiter)
		a.armCooldownLocked(now)
	}
	a.mu.Unlock()

	select {
	case wake := <-waiter.ch:
		return a.completeWaiterWake(ctx, waiter, wake)
	case <-ctx.Done():
		return a.cancelWaiter(ctx, waiter)
	}
}

func (a *resumeQuotaArbiter) completeWaiterWake(ctx context.Context, waiter *resumeQuotaWaiter, wake resumeWaitWake) bool {
	if wake == wakeTurnstile {
		return a.waitAtTurnstile(ctx, waiter.interactive, waiter.peek)
	}
	if waiter.peek {
		a.releasePeek(waiter.interactive)
		return ctx.Err() == nil
	}
	if ctx.Err() != nil {
		a.release(waiter.interactive)
		return false
	}
	return true
}

func (a *resumeQuotaArbiter) cancelWaiter(ctx context.Context, waiter *resumeQuotaWaiter) bool {
	a.mu.Lock()
	if !waiter.dispatched {
		if waiter.interactive {
			a.highWaiters = removeResumeWaiter(a.highWaiters, waiter)
		} else {
			a.lowWaiters = removeResumeWaiter(a.lowWaiters, waiter)
		}
		now := time.Now()
		a.drainAvailableToWaitersLocked(now)
		a.promoteNextTurnstileLocked(now)
		a.armCooldownLocked(now)
		a.mu.Unlock()
		return false
	}
	a.mu.Unlock()

	wake := <-waiter.ch
	if wake == wakeTurnstile {
		a.leaveTurnstile(false, waiter.interactive, waiter.peek)
		return false
	}
	if waiter.peek {
		a.releasePeek(waiter.interactive)
	} else {
		a.release(waiter.interactive)
	}
	_ = ctx
	return false
}

func (a *resumeQuotaArbiter) waitAtTurnstile(ctx context.Context, interactive, peek bool) bool {
	select {
	case <-ctx.Done():
		a.leaveTurnstile(false, interactive, peek)
		return false
	case a.slots <- struct{}{}:
		a.leaveTurnstile(true, interactive, peek)
		if peek {
			return ctx.Err() == nil
		}
		if ctx.Err() != nil {
			a.release(interactive)
			return false
		}
		return true
	}
}

func (a *resumeQuotaArbiter) leaveTurnstile(acquired, interactive, peek bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	a.turnstileBusy = false
	if acquired {
		if peek {
			if interactive {
				a.lastInteractiveAt = now
			}
			a.handOffOrFreeTokenLocked(now)
		} else {
			a.recordAcquireLocked(now, interactive, true)
		}
	}
	a.drainAvailableToWaitersLocked(now)
	a.promoteNextTurnstileLocked(now)
	a.armCooldownLocked(now)
}

func (a *resumeQuotaArbiter) releasePeek(interactive bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if interactive {
		a.lastInteractiveAt = now
	}
	a.handOffOrFreeTokenLocked(now)
	a.armCooldownLocked(now)
}

func (a *resumeQuotaArbiter) release(interactive bool) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if interactive {
		if a.activeInteractive > 0 {
			a.activeInteractive--
		}
		a.lastInteractiveAt = now
	} else if a.activeRecovery > 0 {
		a.activeRecovery--
	}
	a.handOffOrFreeTokenLocked(now)
	a.drainAvailableToWaitersLocked(now)
	a.promoteNextTurnstileLocked(now)
	a.armCooldownLocked(now)
}

func (a *resumeQuotaArbiter) handOffOrFreeTokenLocked(now time.Time) {
	lowWaiting := len(a.lowWaiters) > 0 || (a.turnstileBusy && !a.turnstileInteractive)
	if len(a.highWaiters) > 0 && a.shouldGrantInteractiveLocked(now, lowWaiting) && (!a.turnstileBusy || !a.turnstileInteractive) {
		waiter := a.popHighWaiterLocked()
		if !waiter.peek {
			a.recordAcquireLocked(now, true, true)
		}
		waiter.dispatched = true
		waiter.ch <- wakeGranted
		return
	}
	if len(a.lowWaiters) > 0 && a.lowEligibleLocked(now) && !a.shouldGrantInteractiveLocked(now, true) && (!a.turnstileBusy || a.turnstileInteractive) {
		waiter := a.popLowWaiterLocked()
		if !waiter.peek {
			a.recordAcquireLocked(now, false, true)
		}
		waiter.dispatched = true
		waiter.ch <- wakeGranted
		return
	}
	if !a.turnstileBusy {
		if waiter := a.popEligibleWaiterLocked(now); waiter != nil {
			if !waiter.peek {
				a.recordAcquireLocked(now, waiter.interactive, true)
			}
			waiter.dispatched = true
			waiter.ch <- wakeGranted
			return
		}
	}
	if a.turnstileBusy && !a.turnstileInteractive && !a.turnstilePeek && a.lowEligibleLocked(now) {
		a.highStreak = 0
	}
	select {
	case <-a.slots:
	default:
	}
	if !a.turnstileBusy && len(a.highWaiters) == 0 && len(a.lowWaiters) == 0 && a.activeInteractive == 0 && a.activeRecovery == 0 {
		a.highStreak = 0
	}
}

func (a *resumeQuotaArbiter) drainAvailableToWaitersLocked(now time.Time) {
	for {
		if !a.hasEligibleWaiterLocked(now) {
			return
		}
		select {
		case a.slots <- struct{}{}:
			waiter := a.popEligibleWaiterLocked(now)
			if waiter == nil {
				<-a.slots
				return
			}
			if !waiter.peek {
				a.recordAcquireLocked(now, waiter.interactive, true)
			}
			waiter.dispatched = true
			waiter.ch <- wakeGranted
		default:
			return
		}
	}
}

func (a *resumeQuotaArbiter) promoteNextTurnstileLocked(now time.Time) {
	if a.turnstileBusy || !a.hasEligibleWaiterLocked(now) {
		return
	}
	waiter := a.popEligibleWaiterLocked(now)
	if waiter == nil {
		return
	}
	a.turnstileBusy = true
	a.turnstileInteractive = waiter.interactive
	a.turnstilePeek = waiter.peek
	waiter.dispatched = true
	waiter.ch <- wakeTurnstile
}

func (a *resumeQuotaArbiter) hasEligibleWaiterLocked(now time.Time) bool {
	if len(a.highWaiters) > 0 {
		return true
	}
	return len(a.lowWaiters) > 0 && a.lowEligibleLocked(now)
}

func (a *resumeQuotaArbiter) popEligibleWaiterLocked(now time.Time) *resumeQuotaWaiter {
	lowEligible := len(a.lowWaiters) > 0 && a.lowEligibleLocked(now)
	if len(a.highWaiters) > 0 && a.shouldGrantInteractiveLocked(now, lowEligible) {
		return a.popHighWaiterLocked()
	}
	if lowEligible {
		return a.popLowWaiterLocked()
	}
	if len(a.highWaiters) > 0 {
		return a.popHighWaiterLocked()
	}
	return nil
}

func (a *resumeQuotaArbiter) popHighWaiterLocked() *resumeQuotaWaiter {
	waiter := a.highWaiters[0]
	a.highWaiters[0] = nil
	a.highWaiters = a.highWaiters[1:]
	return waiter
}

func (a *resumeQuotaArbiter) popLowWaiterLocked() *resumeQuotaWaiter {
	waiter := a.lowWaiters[0]
	a.lowWaiters[0] = nil
	a.lowWaiters = a.lowWaiters[1:]
	return waiter
}

func removeResumeWaiter(slice []*resumeQuotaWaiter, target *resumeQuotaWaiter) []*resumeQuotaWaiter {
	for i, w := range slice {
		if w == target {
			copy(slice[i:], slice[i+1:])
			slice[len(slice)-1] = nil
			return slice[:len(slice)-1]
		}
	}
	return slice
}
