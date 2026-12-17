module dispatchRecovery {
  type State = {
    gen: int, wake: bool, routed: bool, direct: int, due: bool, passed: bool,
    snapshot: int, second: int, queued: Set[int], receipts: Set[int], failed: bool,
    epoch: int, owner: int, expired: bool, locked: bool, stale: int,
    turn: int, resume: int, commits: int, invalid: bool
  }
  var s: State
  action init = s' = {
    gen: 1, wake: true, routed: false, direct: 0, due: false, passed: false,
    snapshot: 0, second: 0, queued: Set(), receipts: Set(), failed: false,
    epoch: 0, owner: 0, expired: false, locked: false, stale: 0,
    turn: 0, resume: 0, commits: 0, invalid: false
  }
  pure def bit(b: bool): int = if (b) 1 else 0
  val pending = s.owner == 0 and s.commits == 0
  val active = bit(s.turn == 1) + bit(s.resume == 1) + bit(s.owner != 0) + bit(s.direct != 0)
  val resumes = bit(s.resume == 1) + bit(s.gen == 2 and s.owner != 0) + bit(s.direct == 2)
  val capacity = active < 2 and (s.gen == 1 or resumes == 0)
  val done = s.commits == 1 and s.turn == 2 and s.resume == 2
  val safe = and {
    pending implies (s.wake or s.queued.contains(s.gen)),
    s.owner != 0 implies (s.epoch == s.gen and not(s.wake)),
    s.expired implies s.owner != 0,
    s.commits <= 1, not(s.invalid), active <= 2, resumes <= 1,
    s.commits == 1 implies s.owner == 0
  }
  temporal progress = eventually(done)

  action newTurn = all { s.turn == 0, active < 2, s' = { ...s, turn: 1 } }
  action finishTurn = all { s.turn == 1, s' = { ...s, turn: 2 } }
  action newResume = all { s.resume == 0, resumes == 0, active < 2, s' = { ...s, resume: 1 } }
  action finishResume = all { s.resume == 1, s' = { ...s, resume: 2 } }

  action route(accept: bool, fallback: bool): bool = all {
    pending, s.wake, not(s.routed), not(accept) or (capacity and s.direct == 0),
    not(fallback) or s.snapshot == 0,
    s' = { ...s, routed: true, direct: if (accept) s.gen else s.direct,
      snapshot: if (fallback) s.gen else s.snapshot }
  }
  action accepted = route(true,false)
  action timeout = route(true,true)
  action busy = route(false,true)
  action crash = all { s.direct != 0, s' = { ...s, direct: 0 } }
  action grace = all { pending, not(s.due), s' = { ...s, due: true } }
  action prefixWith(advance: bool): bool = all {
    pending, s.wake, s.due, not(s.passed),
    s' = { ...s, passed: advance }
  }
  action prefix = prefixWith(true)
  action scan = all {
    pending, s.due, s.wake, s.passed, s.snapshot == 0, not(s.receipts.contains(s.gen)),
    s' = { ...s, snapshot: s.gen }
  }
  action parallelScan = all {
    pending, s.due, s.passed, s.wake, s.snapshot == s.gen, s.second == 0, not(s.receipts.contains(s.gen)),
    s' = { ...s, second: s.gen }
  }
  action secondPublish = all {
    s.second != 0,
    s' = { ...s, queued: s.queued.union(Set(s.second)),
      receipts: s.receipts.union(Set(s.second)), second: 0 }
  }
  action sendFailure = all {
    s.snapshot != 0, not(s.failed),
    s' = { ...s, failed: true, snapshot: 0, passed: false }
  }
  action publish = all {
    s.snapshot != 0,
    s' = { ...s, queued: s.queued.union(Set(s.snapshot)),
      receipts: s.receipts.union(Set(s.snapshot)), snapshot: 0 }
  }
  action loseAck = all {
    pending, s.wake, not(s.failed), s.receipts.contains(s.gen),
    s' = { ...s, receipts: s.receipts.exclude(Set(s.gen)), failed: true, passed: false }
  }
  action markWith(g: int, guarded: bool): bool = all {
    s.receipts.contains(g),
    s' = { ...s, receipts: s.receipts.exclude(Set(g)), wake: s.wake and guarded and s.gen != g }
  }
  action mark = {
    nondet g = Set(1,2).oneOf()
    markWith(g,true)
  }
  action claimWith(direct: bool, g: int, guarded: bool): bool = all {
    pending, not(guarded) or g == s.gen,
    if (direct) s.direct == g else (s.queued.contains(g) and capacity),
    s' = { ...s, owner: if (direct) 1 else 2, epoch: s.epoch+1, wake: false,
      direct: if (direct) 0 else s.direct,
      queued: if (direct) s.queued else s.queued.exclude(Set(g)),
      invalid: s.invalid or s.gen != g }
  }
  action claimDirect = claimWith(true,s.gen,true)
  action claimGlobal = claimWith(false,s.gen,true)
  action expire = all {
    s.owner != 0, not(s.expired), s.gen == 1, s' = { ...s, expired: true, locked: true }
  }
  action unlock = all { s.locked, s' = { ...s, locked: false } }
  action sweep = all {
    s.expired, not(s.locked),
    s' = { ...s, gen: 2, owner: 0, expired: false, stale: s.epoch,
      routed: false, due: true, passed: false, wake: true }
  }
  action lateWith(fenced: bool): bool = all {
    s.stale > 0,
    s' = { ...s, stale: 0, commits: s.commits + bit(not(fenced)), invalid: s.invalid or not(fenced) }
  }
  action commit = all {
    s.owner != 0, not(s.expired),
    s' = { ...s, owner: 0, commits: s.commits+1 }
  }
  action idle = all { done, s' = s }
  action step = any {
    newTurn, finishTurn, newResume, finishResume, accepted, timeout, busy, crash,
    grace, prefix, scan, parallelScan, secondPublish, sendFailure, publish, loseAck, mark, claimDirect, claimGlobal, expire,
    unlock, sweep, lateWith(true), commit, idle
  }
}
