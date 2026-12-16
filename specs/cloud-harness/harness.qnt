module harness {
  type State = {
    msg: str, owner: int, epoch: int, live: bool,
    tickets: int -> int, claims: int, budget: int,
    retry: int, deferred: int, hydrated: int,
    outcome: str, replies: int, stale: bool, received: Set[int], calls: int
  }
  var s: State
  pure val workers = Set(1, 2)

  action init = s' = {
    msg: "ready", owner: 1, epoch: 0, live: false,
    tickets: Map(1 -> 0, 2 -> 0), claims: 0, budget: 4,
    retry: 0, deferred: 0, hydrated: 0,
    outcome: "pending", replies: 0, stale: false, received: Set(), calls: 0
  }

  def current(w: int): bool = s.live and s.tickets.get(w) == s.epoch
  def clear(w: int): int -> int = s.tickets.set(w, 0)
  val parked = Set("waiting_budget", "waiting_tool").contains(s.outcome)
  val settled = Set("completed", "failed", "rejected").contains(s.outcome)
  val endDelivery = settled or parked
  val done = settled and s.msg == "acked"
  val uniqueLease = workers.filter(w => current(w)).size() <= 1
  val fenced = not(s.stale) and s.epoch == s.claims
  val once = s.replies <= 1 and s.replies <= s.calls and s.calls <= s.claims
  val recoverable = s.msg != "acked" or endDelivery
  val retryPreserved = settled or (s.retry == s.deferred and (not(s.live) or s.hydrated == s.deferred))
  val consistent = (not(endDelivery) or not(s.live)) and
    s.replies == (if (s.outcome == "completed") 1 else 0)
  val safe = uniqueLease and fenced and once and recoverable and retryPreserved and consistent
  temporal progress = eventually(done)

  action move = all {
    s.budget > 0,
    s' = { ...s, owner: 3 - s.owner, budget: s.budget - 1 }
  }
  action claimWithRetry(w: int, restore: bool): bool = all {
    s.msg == "ready", w == s.owner, s.tickets.get(w) == 0,
    not(endDelivery), not(s.live),
    s' = { ...s, msg: "flight", epoch: s.epoch + 1, claims: s.claims + 1, live: true,
           hydrated: if (restore) s.retry else 0, tickets: s.tickets.set(w, s.epoch + 1) }
  }
  action claim(w: int): bool = claimWithRetry(w, true)
  action response(w: int): bool = all {
    current(w), not(s.received.contains(w)),
    s' = { ...s, received: s.received.union(Set(w)), calls: s.calls + 1 }
  }
  action crash(w: int, split: bool): bool = all {
    current(w), s.budget > 0,
    s' = { ...s, tickets: clear(w), received: s.received.exclude(Set(w)), budget: s.budget - 1,
           replies: if (split) s.replies + 1 else s.replies }
  }
  action expire = {
    val active = workers.exists(w => current(w))
    all {
      s.live, not(active) or s.budget > 0,
      s' = { ...s, live: false, budget: if (active) s.budget - 1 else s.budget }
    }
  }
  action redeliver = all {
    Set("flight", "nakPending").contains(s.msg), not(s.live) or s.budget > 0,
    s' = { ...s, msg: "ready", budget: if (s.live) s.budget - 1 else s.budget }
  }
  action busy(w: int, ackBusy: bool): bool = all {
    s.msg == "ready", w == s.owner, s.tickets.get(w) == 0, s.live, s.budget > 0,
    s' = { ...s, budget: s.budget - 1, msg: if (ackBusy) "acked" else "delay" }
  }
  action deferRetry(w: int): bool = all {
    current(w), not(s.received.contains(w)), s.budget > 0, not(settled),
    s' = { ...s, live: false, tickets: clear(w), received: s.received.exclude(Set(w)),
           retry: s.hydrated + 1, deferred: s.deferred + 1,
           msg: if (s.msg == "flight") "nakPending" else s.msg, budget: s.budget - 1 }
  }
  action delayedNak = all {
    s.msg == "nakPending",
    s' = { ...s, msg: "delay" }
  }
  action wake = all {
    s.msg == "delay",
    s' = { ...s, msg: "ready" }
  }
  action lostLease(w: int, ackMismatch: bool): bool = all {
    s.tickets.get(w) != 0, not(current(w)),
    s' = { ...s, tickets: clear(w), received: s.received.exclude(Set(w)), msg: if (ackMismatch) "acked" else s.msg }
  }
  action parkBudget(w: int): bool = all {
    current(w), not(s.received.contains(w)), s.budget > 0,
    s' = { ...s, tickets: clear(w), received: s.received.exclude(Set(w)), live: false, outcome: "waiting_budget", budget: s.budget - 1 }
  }
  action resumeBudget = all {
    s.outcome == "waiting_budget", s.msg == "acked",
    s' = { ...s, outcome: "pending", msg: "ready" }
  }
  action parkTool(w: int): bool = all {
    current(w), not(s.received.contains(w)), s.budget > 0,
    s' = { ...s, tickets: clear(w), received: s.received.exclude(Set(w)), live: false, outcome: "waiting_tool", budget: s.budget - 1 }
  }
  action resumeTool(reuseID: bool): bool = all {
    s.outcome == "waiting_tool", s.msg == "acked",
    s' = { ...s, outcome: "pending", msg: if (reuseID) "acked" else "ready" }
  }
  action finish(w: int, fence: bool, result: str): bool = all {
    s.tickets.get(w) != 0, s.live, not(settled),
    not(fence) or current(w),
    s' = { ...s, replies: if (result == "completed") s.replies + 1 else s.replies,
           outcome: result, live: false, retry: 0,
           tickets: clear(w), received: s.received.exclude(Set(w)), stale: not(current(w)) }
  }
  action commit(w: int): bool = all { s.received.contains(w), finish(w, true, "completed") }
  action ack = all {
    endDelivery, Set("ready", "flight").contains(s.msg),
    s' = { ...s, msg: "acked" }
  }
  action failTurn(w: int): bool = all { not(s.received.contains(w)), finish(w, true, "failed") }
  action rejectTurn(w: int): bool = all { not(s.received.contains(w)), finish(w, true, "rejected") }
  action idleStep = all { done, s' = s }
  action step = {
    nondet w = workers.oneOf()
    any {
      move, expire, redeliver, delayedNak, wake, ack,
      claim(w), response(w), crash(w, false), deferRetry(w), lostLease(w, false),
      commit(w), failTurn(w), rejectTurn(w),
      busy(w, false), parkBudget(w), resumeBudget, parkTool(w), resumeTool(false),
      idleStep
    }
  }
}
