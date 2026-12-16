module recoveryWorkers {
  pure val workers = Set(1,2)
  pure val attempts = Set(1,2,3)
  type State = { pending: Set[int], paid: Set[int], scans: Set[int], hints: Set[int], cold: Set[int],
    owner: int, staged: Set[int], busy: bool, charges: int, blocked: bool, failed: bool }
  var s: State
  action init = s' = { pending: attempts, paid: Set(), scans: Set(), hints: Set(), cold: Set(), owner: 0,
    staged: Set(), busy: true, charges: 0, blocked: false, failed: false }
  val done = s.pending == Set() and s.scans == Set() and s.cold == Set() and s.owner == 0
  val safe = and {
    s.pending.union(s.paid) == attempts, s.pending.intersect(s.paid) == Set(),
    s.hints.subseteq(s.scans), s.charges == s.paid.size(), s.staged.subseteq(s.pending), not(s.blocked),
    s.busy implies (s.pending.contains(1) and not(s.staged.contains(1)))
  }
  temporal progress = eventually(done)
  action scan(w: int): bool = all {
    s.pending != Set(), not(s.busy and s.pending == Set(1)), s.owner == 0 or s.pending.contains(3), not(s.scans.contains(w)), s.owner != w, not(s.cold.contains(w)),
    s' = { ...s, scans: s.scans.union(Set(w)) }
  }
  action claimWith(w: int, skip: bool, recheck: bool): bool = all {
    s.scans.contains(w), not(s.hints.contains(w)), s.owner == 0,
    val candidates = if (recheck) s.pending else attempts
    val ready = if (s.busy) candidates.exclude(Set(1)) else candidates
    s' = { ...s, owner: w, scans: s.scans.exclude(Set(w)), staged: ready.intersect(Set(1,2)),
      blocked: s.busy and not(skip) }
  }
  action probe(w: int): bool = all {
    s.scans.contains(w), s.owner != 0, not(s.hints.contains(w)),
    s' = { ...s, hints: s.hints.union(Set(w)) }
  }
  action skipWith(w: int, discard: bool): bool = all {
    s.scans.contains(w), s.owner != 0 or s.hints.contains(w),
    s' = { ...s, hints: s.hints.exclude(Set(w)),
      pending: if (discard) s.pending.exclude(Set(1,2)) else s.pending, scans: s.scans.exclude(Set(w)), cold: s.cold.union(Set(w)) }
  }
  action skipSession(w: int): bool = skipWith(w,false)
  action settleCold(w: int): bool = all {
    s.cold.contains(w),
    val paid = s.pending.intersect(Set(3))
    s' = { ...s, cold: s.cold.exclude(Set(w)), pending: s.pending.exclude(paid),
      paid: s.paid.union(paid), charges: s.charges + paid.size() }
  }
  action finish = all {
    s.owner != 0,
    val paid = s.staged
    s' = { ...s, owner: 0, cold: s.cold.union(Set(s.owner)), staged: Set(), pending: s.pending.exclude(paid),
      paid: s.paid.union(paid), charges: s.charges + paid.size() }
  }
  action abort = all {
    s.owner != 0, not(s.failed),
    s' = { ...s, owner: 0, staged: Set(), failed: true }
  }
  action release = all {
    s.busy, s.pending == Set(1), s.owner == 0,
    s' = { ...s, busy: false }
  }
  action idle = all { done, s' = s }
  action step = {
    nondet w = workers.oneOf()
    any { scan(w), probe(w), claimWith(w,true,true), skipSession(w), settleCold(w), finish, abort, release, idle }
  }
}
