module settlementLock {
  type State = { owner: int, committed: Set[int], bound: Set[int], fees: int, tokens: int,
    warm: bool, expired: bool, rollback: bool, replayed: bool, gate: bool,
    bypass: bool, writes: int }
  var s: State
  action init = s' = { owner: 0, committed: Set(), bound: Set(), fees: 0, tokens: 0,
    warm: true, expired: false, rollback: false, replayed: false, gate: false,
    bypass: false, writes: 0 }
  pure def cost(i: int): int = if (i == 1) 2 else 3
  val total = (if (s.committed.contains(1)) 2 else 0) + (if (s.committed.contains(2)) 3 else 0)
  val safe = and {
    s.bound == s.committed, s.fees == total, s.warm implies s.tokens == 10 * total,
    s.writes == s.committed.size(), not(s.bypass)
  }
  val done = s.committed.size() == 2 and s.owner == 0 and s.gate and s.replayed and s.warm
  temporal progress = eventually(done)
  action acquire(i: int): bool = all {
    s.owner == 0, not(s.committed.contains(i)), s' = { ...s, owner: i }
  }
  action worker = acquire(1)
  action recovery = acquire(2)
  action abort = all {
    s.owner != 0, not(s.rollback), s' = { ...s, owner: 0, rollback: true }
  }
  action commitWith(fresh: bool, both: bool, bind: bool): bool = all {
    s.owner != 0,
    val amount = cost(s.owner)
    s' = { ...s, owner: 0, committed: s.committed.union(Set(s.owner)),
      bound: if (bind) s.bound.union(Set(s.owner)) else s.bound,
      fees: (if (fresh) s.fees else 0) + amount,
      tokens: s.tokens + (if (s.warm and both) 10 * amount else 0), writes: s.writes + 1 }
  }
  action commit = commitWith(true,true,true)
  action invalidate = all {
    s.owner == 0, not(s.expired), not(done), s' = { ...s, warm: false, expired: true }
  }
  action rebuild = all {
    s.owner == 0, not(s.warm), s' = { ...s, warm: true, tokens: total * 10 }
  }
  action replayWith(unique: bool): bool = all {
    s.owner == 0, not(s.replayed), s.committed.contains(1),
    s' = { ...s, replayed: true, writes: s.writes + (if (unique) 0 else 1) }
  }
  action replay = replayWith(true)
  action checkWith(fresh: bool): bool = all {
    s.owner == 0, not(s.gate),
    val seen = if (fresh) s.fees else 0
    s' = { ...s, gate: true, bypass: total >= 5 and seen < 5 }
  }
  action gate = checkWith(true)
  action idleStep = all { done, s' = s }
  action step = any { worker, recovery, abort, commit, invalidate, rebuild, replay, gate, idleStep }
}
