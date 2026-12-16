module softBudget {
  type State = { phase: str, epoch: int, owner: int, sends: int, checks: int,
    atStart: int, other: bool, marked: bool, first: int, second: int,
    tokens: int, spent: int, replayed: bool, stale: bool, unknown: bool }
  var s: State
  pure val limit = 8
  pure val rate = 2
  action init = s' = { phase: "ready", epoch: 1, owner: 1, sends: 0, checks: 0,
    atStart: 0, other: false, marked: false, first: 0, second: 0,
    tokens: 0, spent: 0, replayed: false, stale: false, unknown: false }

  val capped = s.spent >= limit
  val running = s.phase == "running"
  val terminal = Set("blocked", "finished").contains(s.phase)
  val done = terminal and s.other
  val actual = (if (s.other) 4 else 0) + s.first + s.second
  val noStartAfterCap = s.atStart < limit
  val exactSettlement = and {
    s.tokens == actual, s.spent == actual * rate,
    s.phase == "finished" implies (if (s.sends == 1) s.first == 3 else s.second == 3),
    s.unknown implies s.first == 0,
    s.marked implies capped,
    Set("denied","blocked").contains(s.phase) implies (capped and s.marked)
  }
  val freshAdmission = s.sends == s.checks and (running implies s.owner == s.epoch)
  val safe = noStartAfterCap and exactSettlement and freshAdmission
  temporal progress = eventually(done)

  action finishOther = all {
    not(s.other),
    s' = { ...s, other: true, tokens: s.tokens + 4, spent: s.spent + 4 * rate }
  }
  action mark = all {
    capped, not(s.marked), not(done), s' = { ...s, marked: true }
  }
  action admit(check: bool, current: bool): bool = {
    val epoch = if (s.phase == "deferred") s.epoch + 1 else s.epoch
    val deny = check and (s.marked or (current and capped))
    all {
      Set("ready", "inline", "deferred", "recovered").contains(s.phase),
      s' = if (deny) { ...s, phase: "denied", epoch: epoch, marked: true }
           else { ...s, phase: "running", atStart: s.spent,
             sends: s.sends + 1, checks: s.checks + (if (check) 1 else 0), epoch: epoch, owner: epoch }
    }
  }
  action start = all { s.phase == "ready", admit(true, true) }
  action retryInline = all { s.phase == "inline", admit(true, true) }
  action reuseInline = all { s.phase == "inline", admit(false, false) }
  action retryDeferred = all { s.phase == "deferred", admit(true, true) }
  action restart = all { s.phase == "recovered", admit(true, true) }
  action park = all { s.phase == "denied", s' = { ...s, phase: "blocked" } }
  action loseAtPark = all {
    s.phase == "denied", s.epoch == 1,
    s' = { ...s, phase: "lost", stale: true }
  }
  action transient = all {
    running, s.sends == 1, s' = { ...s, phase: "inline" }
  }
  action deferRetry = all {
    running, s.sends == 1,
    s' = { ...s, phase: "deferred", marked: s.spent + rate >= limit, first: 1, tokens: s.tokens + 1, spent: s.spent + rate }
  }
  action crash = all {
    s.sends == 1, s.epoch == 1, running or s.phase == "inline" or s.phase == "deferred",
    s' = { ...s, phase: "lost", unknown: running }
  }
  action takeover = all {
    s.phase == "lost" or (s.phase == "deferred" and s.epoch == 1),
    s' = { ...s, phase: "recovered", epoch: 2 }
  }
  action staleWith(fenced: bool): bool = all {
    s.phase == "recovered", not(s.stale),
    s' = if (fenced) { ...s, stale: true }
         else { ...s, stale: true, phase: "running", sends: s.sends + 1,
           checks: s.checks + 1, atStart: s.spent }
  }
  action staleWorker = staleWith(true)
  action finishWith(allowOver: bool): bool = {
    val delta = if (allowOver or not(capped)) 3 else 0
    all {
      running,
      s' = { ...s, phase: "finished", marked: s.spent + delta * rate >= limit, first: if (s.sends == 1) 3 else s.first,
        second: if (s.sends == 2) 3 else 0, tokens: s.tokens + delta, spent: s.spent + delta * rate }
    }
  }
  action finish = finishWith(true)
  action replayWith(once: bool): bool = all {
    not(s.replayed), s.first > 0 or s.second > 0,
    s' = { ...s, replayed: true, tokens: s.tokens + (if (once) 0 else s.first + s.second),
      spent: s.spent + (if (once) 0 else (s.first + s.second) * rate) }
  }
  action replay = replayWith(true)
  action idleStep = all { done, s' = s }
  action common = any { park, loseAtPark, finishOther, mark, start, retryDeferred, restart,
    transient, deferRetry, crash, takeover, staleWorker, finish, replay, idleStep }
  action legacyStep = any { common, reuseInline }
  action step = any { common, retryInline }
}
