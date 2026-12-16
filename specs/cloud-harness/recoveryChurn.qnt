module recoveryChurn {
  type State = { cursor: int, pending: Set[int], wait2: int, wait3: int, paid: Set[int] }
  var s: State
  action init = s' = { cursor: 0, pending: Set(2,3), wait2: 0, wait3: 0, paid: Set() }
  pure val ordinary = Set(2,3)
  val safe = and {
    s.wait2 < 3, s.wait3 < 3,
    s.paid.intersect(s.pending) == Set(),
    not(s.pending.contains(2)) implies s.wait2 == 0,
    not(s.pending.contains(3)) implies s.wait3 == 0
  }
  temporal progress = and {
    always(s.pending.contains(2) implies eventually(s.paid.contains(2))),
    always(s.pending.contains(3) implies eventually(s.paid.contains(3)))
  }
  pure def oldest(ids: Set[int]): int = if (ids.contains(1)) 1 else if (ids.contains(2)) 2 else 3
  action sweepWith(arrivals: Set[int], limit: int, rotate: bool): bool = all {
    val ready = s.pending.union(arrivals)
    val ids = ready.union(Set(1))
    val remaining = ids.filter(i => i > s.cursor)
    val page = if (remaining == Set()) ids else remaining
    val a = oldest(page)
    val rest = page.exclude(Set(a))
    val b = if (limit == 2 and rest != Set()) oldest(rest) else a
    val settled = ready.intersect(Set(a,b))
    val pending = ready.exclude(settled)
    s' = {
      cursor: if (rotate and page.size() >= limit) b else 0, pending: pending,
      wait2: if (pending.contains(2)) s.wait2 + 1 else 0,
      wait3: if (pending.contains(3)) s.wait3 + 1 else 0, paid: settled }
  }
  action step = {
    nondet arrivals = ordinary.powerset().oneOf()
    nondet limit = Set(1,2).oneOf()
    sweepWith(arrivals,limit,true)
  }
}
