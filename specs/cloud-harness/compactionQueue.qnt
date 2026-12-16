module compactionQueue {
  type State = { phase: str, second: str, dispatch: bool, more: bool, attempts: int,
    stale: bool, probed: bool, writes: int, cutoff: int, resumed: int }
  var s: State
  action init = s' = { phase: "model", second: "queued", dispatch: false, more: false,
    attempts: 0, stale: false, probed: false, writes: 0, cutoff: 0, resumed: 0 }
  val settled = Set("completed", "failed", "interrupted").contains(s.phase)
  val done = s.second == "completed" and not(s.stale)
  val safe = and {
    s.dispatch == (settled and s.second == "queued"),
    s.second != "queued" implies settled,
    s.writes <= 1,
    s.cutoff == (if (s.writes == 0) 0 else if (s.more) 3 else 2),
    s.phase == "resume" implies (s.more and s.writes == 1),
    s.resumed <= 1,
    s.phase == "completed" implies (s.writes == 1 and (s.more == (s.resumed == 1)))
  }
  temporal progress = eventually(done)
  action prepare(more: bool): bool = all {
    s.phase == "model", s' = { ...s, phase: "pending", more: more }
  }
  action textReply = prepare(false)
  action toolResult = prepare(true)
  action claim = all {
    Set("pending", "expired").contains(s.phase),
    s' = { ...s, phase: "running", attempts: s.attempts + 1 }
  }
  action probe = all {
    not(settled), not(s.probed), s' = { ...s, probed: true }
  }
  action expire = all {
    s.phase == "running", s.attempts == 1, s' = { ...s, phase: "expired", stale: true }
  }
  action lateWith(fenced: bool): bool = all {
    s.stale, s' = { ...s, stale: false, writes: if (fenced) s.writes else s.writes + 1 }
  }
  action late = lateWith(true)
  action failAttempt = all {
    s.phase == "running",
    s' = { ...s, phase: if (s.attempts < 3) "pending" else "failed", dispatch: s.attempts >= 3 }
  }
  action saveWith(gated: bool): bool = all {
    s.phase == "running", s' = { ...s, writes: s.writes + 1, cutoff: if (s.more) 3 else 2,
      phase: if (s.more) "resume" else "completed", dispatch: not(gated and s.more) }
  }
  action save = saveWith(true)
  action resume = all {
    s.phase == "resume", s' = { ...s, phase: "completed", resumed: s.resumed + 1, dispatch: true }
  }
  action interrupt = all {
    not(settled), s.phase != "model",
    s' = { ...s, phase: "interrupted", dispatch: true, stale: s.stale or s.phase == "running" }
  }
  action claimNext = all {
    s.dispatch, s' = { ...s, second: "running", dispatch: false }
  }
  action finishNext = all {
    s.second == "running", s' = { ...s, second: "completed" }
  }
  action idleStep = all { done, s' = s }
  action step = any { textReply, toolResult, claim, probe, expire, late, failAttempt, save,
    resume, interrupt, claimNext, finishNext, idleStep }
}
