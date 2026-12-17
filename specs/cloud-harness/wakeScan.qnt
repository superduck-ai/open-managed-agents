module wakeScan {
  type State = {
    blocked: int, tail: int, ceiling: int, cursor: int,
    pending: Set[int], published: Set[int], roundReads: int, crossed: bool
  }
  var s: State
  pure val initial = 9
  pure val maxTail = 11
  action start(n: int): bool = s' = {
    blocked: n, tail: initial, ceiling: 0, cursor: 0,
    pending: 1.to(initial), published: Set(), roundReads: 0, crossed: false
  }
  action init = {
    nondet n = Set(0,1,4,8).oneOf()
    start(n)
  }
  val healthy = s.pending.filter(i => i > s.blocked)
  val done = healthy == Set()
  val safe = and {
    s.pending.union(s.published) == 1.to(s.tail),
    s.pending.intersect(s.published) == Set(),
    s.published.forall(i => i > s.blocked),
    s.cursor <= s.ceiling, s.ceiling <= s.tail, not(s.crossed),
    s.roundReads <= s.tail,
    s.cursor > 0 implies s.roundReads <= s.cursor
  }
  temporal progress = eventually(always(done))
  action arrive = all {
    not(done), s.tail < maxTail,
    s' = { ...s, tail: s.tail+1, pending: s.pending.union(Set(s.tail+1)) }
  }
  action repair = all {
    s.blocked > 0,
    s' = { ...s, blocked: 0 }
  }
  val endOfScan = if (s.ceiling == 0) s.tail else s.ceiling
  action readWith(resume: bool, bounded: bool): bool = all {
    not(done),
    val upper = if (bounded) endOfScan else s.tail
    val eligible = s.pending.filter(i => i > s.cursor and i <= upper)
    val first = eligible.filter(i => eligible.forall(j => i <= j))
    val sent = first.intersect(healthy)
    val position = first.fold(0, (a, i) => a+i)
    val more = resume and position > 0 and position < upper
    s' = { ...s, pending: s.pending.exclude(sent), published: s.published.union(sent),
      cursor: if (more) position else 0, ceiling: if (more) upper else 0,
      roundReads: (if (s.cursor == 0) 0 else s.roundReads)+1, crossed: s.crossed or upper > endOfScan }
  }
  action read = readWith(true,true)
  action idle = all { done, s' = s }
  action step = any { read, repair, arrive, idle }
}
