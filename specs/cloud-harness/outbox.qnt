module outbox {
  type Publisher = { stage: str, gen: int }
  type State = {
    gen: int, pending: bool, pubs: int -> Publisher,
    seen: Set[int], queued: int -> int, effects: int -> int, faults: int
  }
  var s: State
  pure val idle = { stage: "idle", gen: 0 }
  pure val ids = Set(1, 2)
  pure val emptyCounts = Map(1 -> 0, 2 -> 0)

  action init = s' = {
    gen: 1, pending: true, pubs: Map(1 -> idle, 2 -> idle),
    seen: Set(), queued: emptyCounts, effects: emptyCounts, faults: 2
  }

  val handled = s.effects.get(s.gen) > 0
  val recoverable = handled or s.queued.get(s.gen) > 0 or
    (s.pending and not(s.seen.contains(s.gen)))
  val once = ids.forall(i => s.effects.get(i) <= 1)
  val safe = recoverable and once
  val done = s.effects == Map(1 -> 1, 2 -> 1) and s.queued == emptyCounts and
    ids.forall(i => s.pubs.get(i) == idle)
  temporal progress = eventually(done)

  action scan(p: int): bool = all {
    s.pending, s.pubs.get(p) == idle,
    s' = { ...s, pubs: s.pubs.set(p, { stage: "sending", gen: s.gen }) }
  }

  action accept(p: int): bool = {
    val g = s.pubs.get(p).gen
    all {
      s.pubs.get(p).stage == "sending",
      s' = { ...s, pubs: s.pubs.set(p, { stage: "accepted", gen: g }),
        seen: s.seen.union(Set(g)),
        queued: if (s.seen.contains(g)) s.queued else s.queued.set(g, s.queued.get(g) + 1) }
    }
  }

  action pubAck(p: int, falseSuccess: bool): bool = all {
    s.pubs.get(p).stage == (if (falseSuccess) "sending" else "accepted"),
    s' = { ...s, pubs: s.pubs.set(p, { stage: "confirmed", gen: s.pubs.get(p).gen }) }
  }

  action mark(p: int, fenced: bool): bool = all {
    s.pubs.get(p).stage == "confirmed",
    s' = { ...s, pubs: s.pubs.set(p, idle),
      pending: s.pending and fenced and s.pubs.get(p).gen != s.gen }
  }

  action crash(p: int): bool = all {
    s.faults > 0, s.pubs.get(p) != idle,
    s' = { ...s, faults: s.faults - 1, pubs: s.pubs.set(p, idle) }
  }

  action expire = all {
    s.faults > 0, s.seen != Set(),
    s' = { ...s, faults: s.faults - 1, seen: Set() }
  }

  action commit(g: int): bool = all {
    g == s.gen, s.queued.get(g) > 0, not(handled),
    s' = { ...s, effects: s.effects.set(g, s.effects.get(g) + 1), pending: false }
  }

  action ack(g: int): bool = all {
    s.queued.get(g) > 0, s.effects.get(g) > 0,
    s' = { ...s, queued: s.queued.set(g, s.queued.get(g) - 1) }
  }

  action advance = all {
    s.gen == 1, handled,
    s' = { ...s, gen: 2, pending: true }
  }

  action idleStep = all { done, s' = s }
  action step = {
    nondet i = ids.oneOf()
    any {
      scan(i), accept(i), pubAck(i, false), mark(i, true), crash(i),
      expire, commit(i), ack(i), advance, idleStep
    }
  }
}
