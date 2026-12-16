module subagent {
  pure val children = Set(1, 2)
  type State = { parent: str, child: int -> str, reports: Set[int],
    wake: bool, consumed: int, cancelled: bool }
  var s: State
  action init = s' = { parent: "delegating", child: Map(1 -> "queued", 2 -> "queued"),
    reports: Set(), wake: false, consumed: 0, cancelled: false }

  def finished(i: int): bool = Set("success", "failed", "interrupted").contains(s.child.get(i))
  val joined = s.reports == children
  val done = Set("resumed", "cancelled").contains(s.parent) and children.forall(i => finished(i))
  val safe = and {
    s.reports.forall(i => finished(i)), s.consumed <= 1,
    s.parent == "resumed" implies joined,
    (s.parent == "waiting" and joined) implies s.wake,
    s.cancelled implies (s.parent == "cancelled" and not(s.wake))
  }
  temporal progress = eventually(done)

  action start(i: int): bool = all {
    not(s.cancelled), s.child.get(i) == "queued",
    s' = { ...s, child: s.child.set(i, "running") }
  }
  action settle(i: int, outcome: str, fenced: bool): bool = {
    val reports = if (s.cancelled and fenced) s.reports else s.reports.union(Set(i))
    all {
      s.child.get(i) == "running" or (s.cancelled and s.child.get(i) == "queued"),
      s' = { ...s, child: s.child.set(i, outcome), reports: reports,
        wake: reports == children and (s.parent == "waiting" or not(fenced)) }
    }
  }
  action park(recheck: bool): bool = all {
    s.parent == "delegating",
    s' = { ...s, parent: "waiting", wake: recheck and joined }
  }
  action resume = all {
    s.parent == "waiting", s.wake,
    s' = { ...s, parent: "resumed", wake: false, consumed: s.consumed + 1 }
  }
  action cancel = all {
    Set("waiting", "delegating").contains(s.parent),
    s' = { ...s, parent: "cancelled", wake: false, cancelled: true }
  }
  action succeedChild(i: int): bool = settle(i, "success", true)
  action failChild(i: int): bool = settle(i, "failed", true)
  action stopChild(i: int): bool = settle(i, "interrupted", true)
  action idleStep = all { done, s' = s }
  action step = {
    nondet i = children.oneOf()
    any {
      start(i), succeedChild(i), failChild(i),
      stopChild(i), park(true), cancel, resume, idleStep
    }
  }
}
