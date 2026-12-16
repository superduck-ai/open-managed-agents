module recoveryScheduler {
  type State = { held: bool, pending: int, charged: int, busyDelay: int, errorDelay: int,
    pages: int, wait: int, fast: int, failures: int, paused: bool, repaired: bool, admitted: bool }
  var s: State
  action init = s' = { held: true, pending: 2, charged: 0, busyDelay: 0, errorDelay: 0,
    pages: 0, wait: 0, fast: 0, failures: 0, paused: false, repaired: false, admitted: false }
  val done = s.pending == 0
  val safe = and {
    s.pending >= 0, s.pending + s.charged == 2, not(s.admitted),
    s.fast <= 3, s.busyDelay <= 500, s.errorDelay <= 30000,
    s.wait <= 30000, s.held and s.errorDelay == 0 implies s.wait <= 500,
    not(s.repaired) implies s.pending >= 1
  }
  temporal progress = eventually(done)
  pure def backoff(old: int, lo: int, hi: int): int =
    if (old == 0) lo else if (2*old > hi) hi else 2*old
  action busyWith(more: bool, fixed: bool, unlimited: bool): bool = all {
    s.held, s.wait == 0,
    val again = more and (unlimited or s.pages < 3)
    val delay = if (again) s.busyDelay else backoff(s.busyDelay,50,500)
    s' = { ...s, busyDelay: delay, errorDelay: 0, pages: if (again) s.pages+1 else 0,
      wait: if (fixed) 5000 else if (again) 0 else delay, fast: if (again) s.fast+1 else 0 }
  }
  action dbError = all {
    not(done), s.failures < 7, s.wait == 0,
    val delay = backoff(s.errorDelay,1000,30000)
    s' = { ...s, failures: s.failures+1, errorDelay: delay, wait: delay, pages: 0, fast: 0 }
  }
  action wake = all { s.wait > 0, s' = { ...s, wait: 0 } }
  action release = all { s.held, s' = { ...s, held: false } }
  action repair = all { s.pending == 1, not(s.repaired), s' = { ...s, repaired: true } }
  action deferred = all {
    s.pending == 1, not(s.repaired), not(s.paused), s.wait == 0,
    s' = { ...s, paused: true, wait: 5000, busyDelay: 0, errorDelay: 0, pages: 0, fast: 0 }
  }
  action settleWith(duplicate: bool, ignorePending: bool): bool = all {
    not(s.held), s.wait == 0, not(done), s.pending == 2 or s.repaired,
    s' = { ...s, charged: s.charged + (if (duplicate) 2 else 1), pending: s.pending-1,
      admitted: s.charged + (if (ignorePending) 0 else s.pending) < 2,
      busyDelay: 0, errorDelay: 0, pages: 0, fast: 0 }
  }
  action idle = all { done, s' = s }
  action step = any {
    all { s.busyDelay < 500, busyWith(true,false,false) },
    all { s.busyDelay < 500, busyWith(false,false,false) },
    dbError, wake, release, repair, deferred, settleWith(false,false), idle
  }
}
