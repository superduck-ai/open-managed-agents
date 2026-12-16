module approval {
  pure val users = Set(1, 2)
  type State = { turn: int, phase: str, granted: Set[int], executed: Set[int],
    snapshots: int -> int, decisions: int -> int, effects: int }
  var s: State
  action init = s' = { turn: 1, phase: "pending_approval", granted: Set(), executed: Set(),
    snapshots: Map(1 -> 0, 2 -> 0), decisions: Map(1 -> 0, 2 -> 0), effects: 0 }
  val safe = and {
    s.executed.subseteq(s.granted), s.effects == s.executed.size(),
    users.forall(i => s.decisions.get(i) <= 1),
    s.phase == "queued" implies s.granted.contains(s.turn)
  }
  val done = s.turn == 2 and s.phase == "closed"
  temporal progress = eventually(done)

  action readChoice(u: int): bool = all {
    s.phase == "pending_approval", s.snapshots.get(u) == 0,
    s' = { ...s, snapshots: s.snapshots.set(u, s.turn) }
  }
  action decide(u: int, allow: bool, fenced: bool): bool = {
    val id = s.snapshots.get(u)
    val valid = not(fenced) or (id == s.turn and s.phase == "pending_approval")
    all {
      id != 0,
      s' = { ...s, snapshots: s.snapshots.set(u, 0),
        decisions: if (valid) s.decisions.set(id, s.decisions.get(id) + 1) else s.decisions,
        granted: if (valid and allow) s.granted.union(Set(id)) else s.granted,
        phase: if (not(valid)) s.phase else if (allow) "staged" else "closed" }
    }
  }
  action promote = all {
    s.phase == "staged", s' = { ...s, phase: "queued" }
  }
  action execute = all {
    s.phase == "queued",
    s' = { ...s, phase: "closed", effects: s.effects + 1, executed: s.executed.union(Set(s.turn)) }
  }
  action interrupt = all {
    s.phase != "closed", s' = { ...s, phase: "closed" }
  }
  action nextTurn = all {
    s.turn == 1, s.phase == "closed", s' = { ...s, turn: 2, phase: "pending_approval" }
  }
  action grant(u: int): bool = decide(u, true, true)
  action deny(u: int): bool = decide(u, false, true)
  action idleStep = all { done, s' = s }
  action step = {
    nondet u = users.oneOf()
    any {
      readChoice(u), grant(u), deny(u), promote,
      execute, interrupt, nextTurn, idleStep
    }
  }
}
