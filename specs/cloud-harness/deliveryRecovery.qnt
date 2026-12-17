module deliveryRecovery {
  type State = {phase: str, remaining: int, age: int, attempts: int, interrupted: bool, pulse: bool}
  var s: State
  action init = s' = {phase: "ready", remaining: 0, age: 0, attempts: 0, interrupted: false, pulse: false}
  action move(target: str, remaining: int, interrupted: bool, advance: bool): bool = s' = {
    phase: target, remaining: remaining,
    age: if (advance and s.age < 6) s.age + 1 else s.age,
    attempts: if (target == "held" and s.attempts < 3) s.attempts + 1 else s.attempts,
    interrupted: interrupted, pulse: not(s.pulse)
  }
  action fetch = all { s.phase == "ready", move("held",0,false,false) }
  action admit = all { s.phase == "held", move("running",0,false,false) }
  action stop = any {
    all { s.phase == "held", move("ready",0,true,false) },
    all { s.phase == "running", move("draining",0,false,false) }
  }
  action crash = all {
    Set("held","running","draining").contains(s.phase),
    move("lost",3,true,false)
  }
  action expire = all { s.phase == "draining", move("ready",0,true,false) }
  action tick = all {
    s.phase == "lost",
    move(if (s.remaining == 1) "ready" else "lost",s.remaining-1,false,true)
  }
  action finish = all {
    Set("running","draining","done").contains(s.phase),
    move("done",0,false,false)
  }
  action step = any { fetch, admit, stop, crash, expire, tick, finish }
  val safe = and {
    (s.phase == "lost") == (s.remaining > 0),
    s.remaining >= 0 and s.remaining <= 3,
    s.phase != "ready" implies s.attempts > 0,
    s.age >= 6 and s.phase == "done" implies s.attempts == 3,
    s.phase == "done" implies not(s.interrupted)
  }
  temporal progress = eventually(always(not(s.interrupted))) implies eventually(always(s.phase == "done"))
}
