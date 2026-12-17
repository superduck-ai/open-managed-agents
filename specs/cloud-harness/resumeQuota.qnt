module resumeQuota {
  type State = { limit: int, direct: int, global: int, turns: int, reserved: bool,
    pulls: int, draining: bool, admittedAfterDrain: bool }
  var s: State
  pure def turnReserve(limit: int): int = (limit + 4) / 5
  pure def capacity(limit: int): int = if (limit < 2) limit else limit - turnReserve(limit)
  action start(limit: int): bool = s' = {
    limit: limit, direct: 0, global: 0, turns: 0, reserved: false,
    pulls: 7, draining: false, admittedAfterDrain: false }
  action nearCapacity = s' = {
    limit: 32, direct: 0, global: 24, turns: 6, reserved: false,
    pulls: 2, draining: false, admittedAfterDrain: false }
  action mixed64 = s' = {
    limit: 64, direct: 2, global: 48, turns: 12, reserved: false,
    pulls: 3, draining: false, admittedAfterDrain: false }
  action coldStart = {
    nondet limit = Set(1,2,3,4,5,6,7,32,64).oneOf()
    start(limit)
  }
  action init = any { coldStart, nearCapacity, mixed64 }
  val resumes = s.direct + s.global
  val quotaUsed = resumes + (if (s.reserved) 1 else 0)
  val active = resumes + s.turns
  val strictReserve = resumes <= s.limit - turnReserve(s.limit)
  val safe = and {
    active <= s.limit, not(s.admittedAfterDrain),
    s.limit >= 2 implies (strictReserve and quotaUsed <= capacity(s.limit))
  }
  val done = s.draining and active == 0 and not(s.reserved)
  temporal progress = eventually(done)
  val open = not(s.draining) and s.pulls > 0
  action directWith(shared: bool, checkDrain: bool): bool = all {
    s.pulls > 0, not(checkDrain) or not(s.draining), active < s.limit,
    s.limit < 2 or (if (shared) quotaUsed else s.direct) < capacity(s.limit),
    s' = { ...s, direct: s.direct+1, pulls: s.pulls-1, admittedAfterDrain: s.draining }
  }
  action directResume = directWith(true,true)
  action globalReserve = all {
    open, not(s.reserved), s.limit < 2 or quotaUsed < capacity(s.limit),
    s' = { ...s, reserved: true, pulls: s.pulls-1 }
  }
  action globalStart = all {
    s.reserved, not(s.draining), active < s.limit,
    s' = { ...s, global: s.global+1, reserved: false }
  }
  action cancelWait = all { s.reserved, s' = { ...s, reserved: false } }
  action turn = all {
    open, active < s.limit,
    s' = { ...s, turns: s.turns+1, pulls: s.pulls-1 }
  }
  action drain = all { not(s.draining), s' = { ...s, draining: true } }
  action finishDirect = all { s.direct > 0, s' = { ...s, direct: s.direct-1 } }
  action finishGlobal = all { s.global > 0, s' = { ...s, global: s.global-1 } }
  action finishTurn = all { s.turns > 0, s' = { ...s, turns: s.turns-1 } }
  action idle = all { done, s' = s }
  action step = any {
    directResume, globalReserve, globalStart, cancelWait, turn, drain,
    finishDirect, finishGlobal, finishTurn, idle
  }
}
