module budget {
  pure val threads = Set(1, 2)
  type State = { phase: int -> str, usage: Set[int], cost: int, limit: int,
    reached: bool, duplicate: bool, blockedStart: bool }
  var s: State
  action init = s' = { phase: Map(1 -> "pending", 2 -> "pending"),
    usage: Set(), cost: 0, limit: 1, reached: false, duplicate: true, blockedStart: false }
  val done = s.usage == threads
  val safe = and {
    s.cost == s.usage.size(), not(s.blockedStart), s.reached == (s.cost >= s.limit),
    threads.forall(t => s.phase.get(t) == "waiting_budget" implies s.reached)
  }
  temporal progress = eventually(done)

  action request(t: int, gated: bool): bool = all {
    s.phase.get(t) == "pending",
    s' = { ...s, phase: s.phase.set(t, if (s.reached and gated) "denied" else "inflight"),
      blockedStart: s.blockedStart or (s.reached and not(gated)) }
  }
  action finish(t: int, idempotent: bool): bool = {
    val repeatCharge = s.usage.contains(t)
    val cost = if (repeatCharge and idempotent) s.cost else s.cost + 1
    all {
      s.phase.get(t) == "inflight" or (repeatCharge and s.duplicate),
      s' = { ...s, usage: s.usage.union(Set(t)), phase: s.phase.set(t, "settled"),
        cost: cost, reached: cost >= s.limit, duplicate: s.duplicate and not(repeatCharge) }
    }
  }
  action park(t: int, recheck: bool): bool = all {
    s.phase.get(t) == "denied",
    s' = { ...s, phase: s.phase.set(t, if (s.reached or not(recheck)) "waiting_budget" else "pending") }
  }
  def adjust(t: int): str = if (s.phase.get(t) == "waiting_budget") "wake_pending" else s.phase.get(t)
  action raiseLimit = all {
    s.reached, s.limit == 1,
    s' = { ...s, limit: 3, reached: false, phase: Map(1 -> adjust(1), 2 -> adjust(2)) }
  }
  action wake(t: int): bool = all {
    s.phase.get(t) == "wake_pending", s' = { ...s, phase: s.phase.set(t, "pending") }
  }
  action idleStep = all { done, s' = s }
  action step = {
    nondet t = threads.oneOf()
    any {
      request(t, true), finish(t, true), park(t, true), raiseLimit, wake(t), idleStep
    }
  }
}
