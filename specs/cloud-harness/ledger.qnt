module ledger {
  type State = { stage: str, rate: int, snapshot: int, tokens: int, cost: int,
    total: int, changed: bool, unknown: bool, replayed: bool, late: bool,
    retryRate: int, retried: bool, raised: bool, bypass: bool, replies: int }
  var s: State
  action init = s' = { stage: "started", rate: 2, snapshot: 2, tokens: 0, cost: 0,
    total: 0, changed: false, unknown: false, replayed: false, late: false,
    retryRate: 0, retried: false, raised: false, bypass: false, replies: 0 }
  val done = s.stage == "settled" and s.retried
  val limit = if (s.raised) 20 else 4
  val safe = and {
    s.snapshot == 2, s.cost == s.tokens * 2,
    s.total == s.cost + s.retryRate, not(s.bypass), s.replies <= 1,
    s.stage == "partial" implies s.tokens == 2,
    s.stage == "settled" implies s.tokens == 3,
    s.stage == "unknown" implies s.tokens == 0,
    s.retried implies s.retryRate > 0
  }
  temporal progress = eventually(done)
  action change = all { not(s.changed), s' = { ...s, changed: true, rate: 5 } }
  action lose = all { s.stage == "started", s' = { ...s, stage: "unknown", unknown: true } }
  action partial = all {
    Set("started","unknown").contains(s.stage),
    s' = { ...s, stage: "partial", tokens: 2, cost: 4, total: s.total + 4 }
  }
  action settleWith(frozen: bool, delta: bool, fenced: bool): bool = {
    val amount = 3 * (if (frozen) s.snapshot else s.rate)
    all {
      s.stage != "settled",
      s' = { ...s, stage: "settled", tokens: 3, cost: amount,
        total: s.total + amount - (if (delta) s.cost else 0),
        replies: s.replies + (if (s.unknown and fenced) 0 else 1) }
    }
  }
  action settle = settleWith(true,true,true)
  action replayWith(once: bool): bool = all {
    s.stage == "settled", not(s.replayed),
    s' = { ...s, replayed: true, total: s.total + (if (once) 0 else s.cost) }
  }
  action replay = replayWith(true)
  action lateWith(monotone: bool): bool = all {
    s.stage == "settled", not(s.late),
    s' = { ...s, late: true, tokens: if (monotone) s.tokens else 2 }
  }
  action late = lateWith(true)
  action raiseLimit = all { not(s.raised), s' = { ...s, raised: true } }
  action retryWith(check: bool): bool = all {
    not(s.retried), s.stage != "started", s.total < limit or not(check),
    s' = { ...s, retried: true, retryRate: s.rate, total: s.total + s.rate,
      bypass: s.total >= limit, replies: if (s.unknown) 1 else s.replies }
  }
  action retry = retryWith(true)
  action idleStep = all { done, s' = s }
  action step = any { change, lose, partial, settle, replay, late, raiseLimit, retry, idleStep }
}
