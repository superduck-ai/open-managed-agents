module budgetHarness {
  type State = { phase: str, capped: bool, raised: bool, denied: bool, attempts: int,
    pending: bool, sent: bool, reclaimed: bool, stale: bool, duplicate: bool,
    late: bool, starts: int, replies: int }
  var s: State
  action init = s' = { phase: "running", capped: false, raised: false, denied: false,
    attempts: 1, pending: false, sent: false, reclaimed: false, stale: false,
    duplicate: false, late: false, starts: 0, replies: 0 }
  val done = s.phase == "completed"
  val waiting = s.phase == "waiting_budget"
  val ready = s.phase == "pending"
  val safe = and {
    waiting implies s.capped,
    s.raised implies not(s.capped),
    s.attempts == (if (waiting or ready) 0 else 1),
    s.pending implies (ready and not(s.sent)),
    s.replies <= s.starts, s.starts <= 1, done == (s.replies == 1)
  }
  temporal progress = eventually(done)
  action reach = all {
    not(done), not(s.capped), not(s.raised), s' = { ...s, capped: true }
  }
  action start = all {
    s.phase == "running", s.starts == 0, not(s.denied),
    s' = { ...s, denied: s.capped, starts: if (s.capped) 0 else 1 }
  }
  action parkWith(recheck: bool, refund: bool): bool = all {
    s.denied, s' = { ...s, denied: false,
      phase: if (s.capped or not(recheck)) "waiting_budget" else "pending",
      attempts: if (s.capped or refund) s.attempts - 1 else s.attempts }
  }
  action park = parkWith(true, true)
  action raiseLimit = all {
    s.capped, not(done), s' = { ...s, raised: true, capped: false,
      pending: waiting, phase: if (waiting) "pending" else s.phase }
  }
  action lateCap = all {
    s.raised, not(done), not(s.late), s' = { ...s, late: true }
  }
  action publish = all {
    s.pending, s' = { ...s, pending: false, sent: true }
  }
  action redeliver = all {
    waiting or (ready and (s.pending or s.sent)), not(s.duplicate),
    s' = { ...s, duplicate: true }
  }
  action claim = all {
    ready, not(s.pending),
    s' = { ...s, phase: "running", reclaimed: true, attempts: s.attempts + 1 }
  }
  action stalePark = all {
    s.reclaimed, not(s.stale), not(done), s' = { ...s, stale: true }
  }
  action commit = all {
    s.starts == 1, not(done), s' = { ...s, phase: "completed", replies: s.replies + 1 }
  }
  action idleStep = all { done, s' = s }
  action step = any { reach, start, park, raiseLimit, lateCap, publish, redeliver,
    claim, stalePark, commit, idleStep }
}
