module leaseTiming {
  type State = {
    ttl: int, beat: int, lag: int, elapsed: int, phase: str, epoch: int,
    starts: int, commits: int, oldReturned: bool, staleWrite: bool, pulse: bool
  }
  var s: State
  pure def interval(ttl: int): int = if (ttl == 30) 5 else if (ttl == 15) 3 else 2
  action beginWith(ttl: int, lag: int): bool = s' = {
    ttl: ttl, beat: interval(ttl), lag: lag, elapsed: 0, phase: "running", epoch: 1,
    starts: 1, commits: 0, oldReturned: false, staleWrite: false, pulse: false
  }
  action init = {
    nondet ttl = Set(10,15,30).oneOf()
    nondet lag = 0.to(31).oneOf()
    beginWith(ttl,lag)
  }
  val due = s.beat + s.lag
  val live = s.elapsed < s.ttl and s.phase == "running" and s.epoch == 1
  action advance = all {
    s.elapsed < due,
    s' = { ...s, elapsed: s.elapsed + 1 }
  }
  action renew = all {
    s.elapsed == due, live,
    s' = { ...s, phase: "renewed" }
  }
  action sweep = all {
    s.phase == "running", s.elapsed >= s.ttl,
    s' = { ...s, phase: "pending" }
  }
  action takeover = all {
    s.phase == "pending",
    s' = { ...s, phase: "claimed", epoch: s.epoch + 1 }
  }
  action repeatStart = all {
    s.phase == "claimed",
    s' = { ...s, phase: "retry", starts: s.starts + 1 }
  }
  action finish = all {
    s.phase == "retry",
    s' = { ...s, phase: "done", commits: s.commits + 1 }
  }
  action oldWith(fence: bool): bool = all {
    s.elapsed == due, not(s.oldReturned), s.phase == "renewed" or not(live),
    val allowed = not(fence) or (s.phase == "renewed" and s.epoch == 1)
    s' = { ...s, oldReturned: true,
      phase: if (s.phase == "renewed") "done" else s.phase,
      commits: if (allowed) s.commits + 1 else s.commits,
      staleWrite: allowed and s.elapsed >= s.ttl }
  }
  action old = oldWith(true)
  val complete = s.phase == "done" and s.oldReturned
  action idle = all { complete, s' = { ...s, pulse: not(s.pulse) } }
  action step = any { advance, renew, sweep, takeover, repeatStart, finish, old, idle }
  val safe = and {
    s.commits <= 1, not(s.staleWrite),
    s.epoch == 2 implies s.elapsed >= s.ttl,
    s.starts == 2 implies s.epoch == 2,
    due < s.ttl implies s.starts == 1 and s.epoch == 1,
    complete implies s.commits == 1,
    complete and due >= s.ttl implies s.starts == 2
  }
  temporal progress = eventually(complete)
}
