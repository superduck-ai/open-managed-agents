module turnQueue {
  pure val threads = Set(1, 2)
  type Lane = { head: int, phase: str, ticket: int, hint: bool }
  type State = { lanes: int -> Lane, budget: int, stale: bool, interrupted: bool }
  var s: State
  pure val initial = { head: 1, phase: "queued", ticket: 0, hint: true }
  action init = s' = { lanes: Map(1 -> initial, 2 -> initial), budget: 1, stale: false, interrupted: false }

  def lane(t: int): Lane = s.lanes.get(t)
  val safe = not(s.stale) and threads.forall(t =>
    (lane(t).phase == "empty") == (lane(t).head == 4) and
    (lane(t).phase == "running" implies lane(t).ticket == lane(t).head))
  val done = threads.forall(t => lane(t).head == 4)
  temporal progress = eventually(done)

  action update(t: int, l: Lane): bool = s' = { ...s, lanes: s.lanes.set(t, l) }
  action publish(t: int, id: int, checkHead: bool): bool = all {
    lane(t).phase == "queued", lane(t).hint, id <= 3, id >= lane(t).head,
    not(checkHead) or id == lane(t).head,
    update(t, { ...lane(t), phase: "published", ticket: id, hint: false })
  }
  action claim(t: int): bool = all {
    lane(t).phase == "published",
    update(t, { ...lane(t), phase: "running" })
  }
  action waitTool(t: int): bool = all {
    lane(t).phase == "running", s.budget > 0,
    s' = { ...s, budget: s.budget - 1,
      lanes: s.lanes.set(t, { ...lane(t), phase: "waiting" }) }
  }
  action wake(t: int): bool = all {
    lane(t).phase == "waiting", update(t, { ...lane(t), phase: "running" })
  }
  action finish(t: int, id: int, fenced: bool): bool = {
    val l = lane(t)
    val valid = id == l.head and l.phase == "running"
    all {
      valid or (id < l.head and s.budget > 0),
      s' = { ...s, budget: if (valid) s.budget else s.budget - 1,
        stale: s.stale or (not(valid) and not(fenced)),
        lanes: if (valid or not(fenced)) s.lanes.set(t,
          { head: l.head + 1, phase: if (l.head == 3) "empty" else "queued", ticket: 0, hint: true })
          else s.lanes }
    }
  }
  action interrupt(t: int): bool = all {
    lane(t).phase != "empty", not(s.interrupted),
    s' = { ...s, interrupted: true, lanes: s.lanes.set(t,
      { head: lane(t).head + 1, phase: if (lane(t).head == 3) "empty" else "queued",
        ticket: 0, hint: true }) }
  }
  action loseHint(t: int): bool = all {
    lane(t).hint, lane(t).phase == "queued", s.budget > 0,
    s' = { ...s, budget: s.budget - 1, lanes: s.lanes.set(t, { ...lane(t), hint: false }) }
  }
  action rescan(t: int): bool = all {
    lane(t).phase == "queued", not(lane(t).hint), update(t, { ...lane(t), hint: true })
  }
  action idleStep = all { done, s' = s }
  action step = {
    nondet t = threads.oneOf()
    nondet id = Set(1, 2, 3).oneOf()
    any {
      publish(t, id, true), claim(t), waitTool(t), wake(t), finish(t, id, true),
      interrupt(t), loseHint(t), rescan(t), idleStep
    }
  }
}
