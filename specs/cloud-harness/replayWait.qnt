module replayWait {
  type State = { phase: str, busy: bool, budget: int, epoch: int,
    holdsSession: bool, holdsConnection: bool, charged: int, bound: int,
    stale: bool, relocked: bool, pulse: bool }
  var s: State
  action init = s' = { phase: "probe", busy: true, budget: 2, epoch: 1,
    holdsSession: false, holdsConnection: false, charged: 0, bound: 0,
    stale: false, relocked: false, pulse: false }
  action probeWith(release: bool): bool = all {
    s.phase == "probe", s.busy, s.budget > 0,
    s' = { ...s, phase: "backoff", holdsSession: not(release), holdsConnection: not(release) }
  }
  action probe = probeWith(true)
  action wake = all {
    s.phase == "backoff",
    s' = { ...s, phase: "probe", budget: s.budget - 1 }
  }
  action resolve(commit: bool): bool = all {
    s.busy,
    s' = { ...s, busy: false, charged: if (commit) 1 else s.charged }
  }
  action enter = all {
    s.phase == "probe", not(s.busy) or s.budget == 0,
    s' = { ...s, phase: "ready" }
  }
  action race = all {
    s.phase == "ready", not(s.busy), not(s.relocked),
    s' = { ...s, relocked: true, busy: true }
  }
  action takeover = all {
    s.epoch == 1, not(s.holdsSession), s.phase != "done",
    s' = { ...s, epoch: 2 }
  }
  action cancel = all {
    s.phase == "probe" or s.phase == "backoff",
    s' = { ...s, phase: "aborted" }
  }
  action lockWith(fence: bool): bool = all {
    s.phase == "ready",
    val accepted = s.epoch == 1 or not(fence)
    s' = { ...s, phase: if (accepted) "locked" else "aborted",
      holdsSession: accepted, holdsConnection: accepted, stale: accepted and s.epoch != 1 }
  }
  action settleWith(check: bool): bool = all {
    s.phase == "locked", not(s.busy),
    s' = { ...s, phase: "done", holdsSession: false, holdsConnection: false,
      charged: if (check and s.charged == 1) 1 else s.charged + 1, bound: s.bound + 1 }
  }
  val complete = (s.phase == "done" or s.phase == "aborted") and not(s.busy)
  action idle = all { complete, s' = { ...s, pulse: not(s.pulse) } }
  action step = any { probe, wake, resolve(true), resolve(false), enter, race, takeover,
    cancel, lockWith(true), settleWith(true), idle }
  val safe = and {
    s.phase == "backoff" implies not(s.holdsSession or s.holdsConnection),
    s.phase == "done" implies s.charged == 1 and s.bound == 1,
    s.phase == "aborted" implies s.bound == 0,
    not(s.stale), s.bound <= s.charged, s.charged <= 1
  }
  temporal progress = eventually(complete)
}
