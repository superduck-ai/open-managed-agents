module recoveryScan {
  type State = { cursor: int, pending: Set[int], charged: int, rounds: int, locked: bool }
  var s: State
  action init = s' = { cursor: 0, pending: Set(2,3), charged: 0, rounds: 0, locked: true }
  val done = s.pending == Set()
  val safe = and {
    s.charged + s.pending.size() == 2,
    s.rounds <= 3, s.rounds == 3 implies done
  }
  temporal progress = eventually(done)
  val eligible = s.pending.union(Set(1))
  val remaining = eligible.filter(i => i > s.cursor)
  val window = if (remaining == Set()) eligible else remaining
  pure def first(ids: Set[int]): int = if (ids.contains(1)) 1 else if (ids.contains(2)) 2 else 3
  action scanWith(limit: int, rotate: bool, distinct: bool, skip: bool, unlock: bool): bool = all {
    not(done),
    val initialID = first(window)
    val rest = window.exclude(Set(initialID))
    val blocked = initialID == 1 and s.locked
    val advance = rest != Set() and limit == 2 and
      (initialID != 1 or (distinct and (not(blocked) or skip)))
    val finalID = if (advance) first(rest) else initialID
    val settled = s.pending.intersect(Set(initialID,finalID))
    s' = { cursor: if (rotate) finalID else 0, pending: s.pending.exclude(settled),
      charged: s.charged + settled.size(), rounds: s.rounds + 1, locked: s.locked and not(unlock) }
  }
  action scan(limit: int, unlock: bool): bool = scanWith(limit,true,true,true,unlock)
  action idleStep = all { done, s' = s }
  action step = any { scan(1,true), scan(1,false), scan(2,true), scan(2,false), idleStep }
}
