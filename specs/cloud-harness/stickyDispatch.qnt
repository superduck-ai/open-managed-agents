module stickyDispatch {
  type State = {
    input: int, wake: bool, eligible: bool, fallback: bool,
    routed: bool, direct: int, queued: Set[int], receipts: Set[int],
    local: bool, expired: bool, owner: int, epoch: int, stale: int, replies: int, invalid: bool
  }
  var s: State
  action init = s' = {
    input: 1, wake: true, eligible: true, fallback: false,
    routed: false, direct: 0, queued: Set(), receipts: Set(),
    local: false, expired: false, owner: 0, epoch: 0, stale: 0, replies: 0, invalid: false
  }
  val done = s.replies == 1
  val pending = not(done) and s.owner == 0
  val durable = s.wake or s.queued.contains(s.input)
  val safe = and {
    pending implies durable, s.replies <= 1, not(s.invalid),
    s.owner != 0 implies (s.eligible and not(s.wake)),
    s.expired implies s.owner != 0,
    done implies s.owner == 0, s.epoch <= s.input
  }
  temporal progress = eventually(done)

  action routeWith(accepted: bool, timeout: bool, markAccepted: bool): bool = all {
    pending, not(s.routed), s.input == 1,
    val global = not(accepted) or timeout
    s' = { ...s, routed: true, direct: if (accepted) s.input else 0,
      wake: s.wake and not(accepted and markAccepted),
      queued: if (global) s.queued.union(Set(s.input)) else s.queued,
      receipts: if (global) s.receipts.union(Set(s.input)) else s.receipts }
  }
  action accepted = routeWith(true,false,false)
  action lostReply = routeWith(true,true,false)
  action fallbackNow = routeWith(false,false,false)
  action dropDirect = all { s.direct != 0, s' = { ...s, direct: 0 } }
  action due = all {
    pending, not(s.fallback), s' = { ...s, eligible: true, fallback: true }
  }
  action publish = all {
    pending, s.fallback, s.eligible, s.wake, not(s.queued.contains(s.input)),
    s' = { ...s, queued: s.queued.union(Set(s.input)), receipts: s.receipts.union(Set(s.input)) }
  }
  action markWith(g: int, guard: bool): bool = all {
    s.receipts.contains(g),
    s' = { ...s, receipts: s.receipts.exclude(Set(g)), wake: s.wake and guard and g != s.input }
  }
  action claimWith(w: int, g: int, checkID: bool, checkClock: bool): bool = all {
    pending, not(checkID) or g == s.input, not(checkClock) or s.eligible,
    (w == 1 and s.direct == g and g > 0) or
      (w == 2 and s.queued.contains(g)) or (w == 3 and s.local and g == s.input),
    s' = { ...s, owner: w, local: false, epoch: s.epoch + 1, wake: false,
      direct: if (w == 1) 0 else s.direct,
      queued: if (w == 2) s.queued.exclude(Set(g)) else s.queued,
      invalid: s.invalid or g != s.input or not(s.eligible) }
  }
  action claim(w: int): bool = claimWith(w,s.input,true,true)
  action advanceWith(delayed: bool, atomicWake: bool): bool = all {
    s.owner != 0, not(s.expired), s.input == 1,
    s' = { ...s, input: s.input + 1, owner: 0, wake: atomicWake,
      eligible: not(delayed), fallback: false, local: true }
  }
  action loseLocal = all { s.local, s' = { ...s, local: false } }
  action expire = all {
    s.owner != 0, not(s.expired), s.stale == 0, s.input < 3,
    s' = { ...s, expired: true }
  }
  action sweep = all {
    s.expired,
    s' = { ...s, input: s.input + 1, stale: s.epoch, owner: 0, expired: false,
      wake: true, eligible: true, fallback: true }
  }
  action lateWith(fence: bool): bool = all {
    s.stale > 0,
    s' = { ...s, stale: 0, invalid: s.invalid or not(fence),
      replies: if (fence) s.replies else s.replies+1 }
  }
  action commitWith(checkLease: bool): bool = all {
    s.owner != 0, not(checkLease) or not(s.expired),
    s' = { ...s, replies: s.replies+1, owner: 0, expired: false, invalid: s.invalid or s.expired }
  }
  action commit = commitWith(true)
  action mark = {
    nondet g = Set(1,2,3).oneOf()
    markWith(g,true)
  }
  action idle = all { done, s' = s }
  action step = any {
    accepted, lostReply, fallbackNow, dropDirect, due, publish, mark,
    claim(1), claim(2), claim(3), advanceWith(true,true), advanceWith(false,true),
    expire, sweep, loseLocal, lateWith(true), commit, idle
  }
}
