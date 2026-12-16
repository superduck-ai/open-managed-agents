module renewal {
  type State = { phase: str, lease: str, result: str, epoch: int, starts: int,
    replies: int, oldDone: bool, stale: bool, probed: bool }
  var s: State
  action init = s' = { phase: "running", lease: "initial", result: "", epoch: 1,
    starts: 1, replies: 0, oldDone: false, stale: false, probed: false }
  val first = s.result == ""
  val live = s.epoch == 1 and s.lease != "none" and not(first)
  val done = s.phase == "completed" and s.oldDone
  val safe = and {
    s.result == "blocked" and s.epoch == 1 implies s.lease == "none" and s.replies == 0,
    s.lease == "extended" implies s.result == "lost",
    s.epoch == 2 implies s.lease != "initial" and s.lease != "extended",
    s.replies <= 1, s.replies <= s.starts,
    s.phase == "completed" iff s.replies == 1,
    s.phase != "running" implies s.lease == "none"
  }
  temporal progress = eventually(done)
  action lost = all { first, s' = { ...s, result: "lost", lease: "extended" } }
  action rollback = all { first, s' = { ...s, result: "rollback" } }
  action waitWith(recheck: bool): bool = all {
    first, s' = { ...s, result: "blocked", lease: if (recheck) "none" else "extended" }
  }
  action blocked = waitWith(true)
  action probe = all { live, not(s.probed), s' = { ...s, probed: true } }
  action release = all { live, s' = { ...s, phase: "pending", lease: "none" } }
  action expire = all { live, s' = { ...s, lease: "none" } }
  action win = all { live, s' = { ...s, phase: "completed", lease: "none", replies: 1, oldDone: true } }
  action lateWith(fenced: bool): bool = all {
    not(first), not(live), not(s.oldDone),
    s' = { ...s, oldDone: true, replies: if (fenced) s.replies else s.replies + 1 }
  }
  action late = lateWith(true)
  action stale = all { not(first), not(live), not(s.stale), s' = { ...s, stale: true } }
  action takeover = all {
    s.epoch == 1, s.lease == "none", s.phase != "completed",
    s' = { ...s, epoch: 2, phase: "running", lease: "new" }
  }
  action start = all { s.epoch == 2, s.starts == 1, s' = { ...s, starts: 2 } }
  action finish = all {
    s.starts == 2, s.lease == "new",
    s' = { ...s, phase: "completed", lease: "none", replies: 1 }
  }
  action idleStep = all { done, s' = s }
  action step = any { lost, rollback, blocked, probe, release, expire, win, late, stale, takeover, start, finish, idleStep }
}
