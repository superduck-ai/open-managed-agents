module confirmedExit {
  type State = {
    owner: str, proof: str, phase: str, epoch: int, age: int,
    started: bool, wakes: int, commits: int, early: bool,
    unsafe: bool, attempts: int, pulse: bool
  }
  var s: State
  action init = s' = {
    owner: "alive", proof: "none", phase: "running", epoch: 1, age: 0,
    started: false, wakes: 0, commits: 0, early: false,
    unsafe: false, attempts: 0, pulse: false
  }
  val owned = s.phase == "running" and s.epoch == 1
  val live = owned and s.age < 3
  val canExecute = live and Set("alive","partition","resumed").contains(s.owner)
  action start = all { canExecute, not(s.started), s' = { ...s, started: true } }
  action oldCommit = all {
    canExecute, s.started,
    s' = { ...s, phase: "done", commits: s.commits + 1 }
  }
  action suspect(kind: str): bool = all {
    live, s.owner == "alive", s.proof == "none",
    s' = { ...s, owner: kind, proof: "suspect" }
  }
  action resume = all {
    Set("paused","partition").contains(s.owner),
    s' = { ...s, owner: "resumed" }
  }
  action crash = all {
    s.owner != "dead",
    s' = { ...s, owner: "dead" }
  }
  action waitChild = all {
    s.owner == "dead", s.proof != "waited",
    s' = { ...s, proof: "waited" }
  }
  action reusedPID = all {
    s.proof == "none", s' = { ...s, proof: "other" }
  }
  action attempt(checkWait: bool, checkIdentity: bool, checkEpoch: bool, checkStart: bool): bool = all {
    s.proof != "none", s.attempts < 2,
    val evidence = not(checkWait) or s.proof != "suspect"
    val sameChild = not(checkIdentity) or s.proof != "other"
    val current = not(checkEpoch) or s.epoch == 1
    val eligible = not(checkStart) or not(s.started)
    val apply = evidence and sameChild and current and eligible and s.phase == "running" and s.age < 3
    s' = { ...s, attempts: s.attempts + 1, early: s.early or apply,
      unsafe: s.unsafe or (apply and (s.owner != "dead" or s.proof != "waited" or s.epoch != 1 or s.started)),
      phase: if (apply) "pending" else s.phase,
      wakes: if (apply) s.wakes + 1 else s.wakes }
  }
  action notify = attempt(true,true,true,true)
  action tick = all { owned, s.age < 3, s' = { ...s, age: s.age + 1 } }
  action sweep = all {
    owned, s.age == 3, s' = { ...s, phase: "pending", wakes: s.wakes + 1 }
  }
  action take = all {
    s.phase == "pending", s' = { ...s, phase: "running", epoch: 2, age: 0 }
  }
  action finish = all {
    s.phase == "running", s.epoch == 2,
    s' = { ...s, phase: "done", commits: s.commits + 1 }
  }
  action idle = all { s.phase == "done", s' = { ...s, pulse: not(s.pulse) } }
  action step = any {
    start, oldCommit, suspect("paused"), suspect("partition"), resume, crash,
    waitChild, reusedPID, notify, tick, sweep, take, finish, idle
  }
  val safe = and {
    not(s.unsafe), s.wakes <= 1, s.commits <= 1,
    s.early implies s.owner == "dead" and not(s.started),
    s.epoch == 2 implies s.wakes == 1,
    s.phase == "done" implies s.commits == 1
  }
  temporal progress = eventually(s.phase == "done")
}
