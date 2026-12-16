module commitUnknown {
  type State = { phase: str, epoch: int, attempts: int, claimResult: str, resolved: bool,
    refunded: bool, repeated: bool, starts: int, writeResult: str, replies: int, acked: bool }
  var s: State
  action init = s' = { phase: "queued", epoch: 0, attempts: 0, claimResult: "", resolved: false,
    refunded: false, repeated: false, starts: 0, writeResult: "", replies: 0, acked: false }
  val recoverable = s.claimResult == "committed" and not(s.resolved)
  val done = s.acked and s.resolved
  val safe = and {
    s.attempts == s.epoch - (if (s.refunded) 1 else 0),
    s.refunded == (s.resolved and s.claimResult == "committed"),
    s.phase == "running" implies s.attempts > 0,
    s.replies <= 1, s.replies <= s.starts,
    s.acked implies (s.replies == 1 and s.phase == "completed")
  }
  temporal progress = eventually(done)
  action claimLost = all {
    s.claimResult == "", s' = { ...s, phase: "running", epoch: 1, attempts: 1, claimResult: "committed" }
  }
  action claimRollback = all {
    s.claimResult == "", s' = { ...s, claimResult: "rolledBack" }
  }
  action resolveWith(refund: bool, fenced: bool): bool = {
    val release = recoverable or (not(fenced) and s.phase == "running" and s.starts == 0)
    all {
      s.claimResult != "", not(s.resolved),
      s' = { ...s, resolved: true, refunded: release,
        phase: if (release) "pending" else s.phase,
        attempts: if (release and refund) s.attempts - 1 else s.attempts }
    }
  }
  action resolveClaim = resolveWith(true, true)
  action repeat = all {
    s.resolved, not(s.repeated), not(s.acked), s' = { ...s, repeated: true }
  }
  action claim = all {
    s.claimResult != "", Set("queued", "pending").contains(s.phase),
    s' = { ...s, phase: "running", epoch: s.epoch + 1, attempts: s.attempts + 1 }
  }
  action start = all {
    s.phase == "running", not(recoverable), s.starts < s.attempts,
    s' = { ...s, starts: s.starts + 1 }
  }
  val writing = s.phase == "running" and s.starts == s.attempts
  action writeLost = all {
    writing, s.writeResult == "",
    s' = { ...s, phase: "completed", writeResult: "committed", replies: s.replies + 1 }
  }
  action writeRollback = all {
    writing, s.writeResult == "",
    s' = { ...s, phase: "pending", writeResult: "rolledBack" }
  }
  action finishRetry = all {
    writing, s.writeResult == "rolledBack",
    s' = { ...s, phase: "completed", replies: s.replies + 1 }
  }
  action ack = all {
    not(s.acked), s.phase == "completed", s' = { ...s, acked: true }
  }
  action idleStep = all { done, s' = s }
  action step = any { claimLost, claimRollback, resolveClaim, repeat, claim, start,
    writeLost, writeRollback, finishRetry, ack, idleStep }
}
