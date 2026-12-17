module claimLock {
  type State = { phase: str, live: bool, scoped: bool, epoch: int,
    invalidGrant: bool, immediateRetry: bool, uncertain: bool, pulse: bool }
  var s: State
  action init = s' = { phase: "begin", live: true, scoped: true, epoch: 0,
    invalidGrant: false, immediateRetry: false, uncertain: false, pulse: false }
  action retire = all {
    s.phase == "begin", s.live,
    s' = { ...s, live: false }
  }
  action wrongTenant = all {
    s.phase == "begin", s.scoped,
    s' = { ...s, scoped: false }
  }
  action competitor = all {
    s.phase == "begin", s.live, s.epoch == 0,
    s' = { ...s, epoch: 1 }
  }
  action lockWith(recheck: bool): bool = all {
    s.phase == "begin",
    val valid = s.live and s.scoped and s.epoch == 0
    s' = { ...s, phase: if (valid or not(recheck)) "locked" else "done" }
  }
  action lock = lockWith(true)
  action cancel = all {
    s.phase == "begin" or s.phase == "locked",
    s' = { ...s, phase: "done", immediateRetry: true }
  }
  action grant = all {
    s.phase == "locked", s' = { ...s, phase: "commit" }
  }
  action finish(committed: bool, lost: bool, retry: bool): bool = all {
    s.phase == "commit",
    s' = { ...s, phase: "done", epoch: if (committed) s.epoch + 1 else s.epoch,
      invalidGrant: committed and (not(s.live) or not(s.scoped)),
      uncertain: lost, immediateRetry: retry }
  }
  action idle = all { s.phase == "done", s' = { ...s, pulse: not(s.pulse) } }
  action step = any { retire, wrongTenant, competitor, lock, cancel, grant,
    finish(true, false, false), finish(true, true, false), finish(false, true, false), idle }
  val safe = not(s.invalidGrant) and s.epoch <= 1 and not(s.uncertain and s.immediateRetry)
  temporal progress = eventually(s.phase == "done")
}
