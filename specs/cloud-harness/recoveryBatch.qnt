module recoveryBatch {
  type State = { pending: int, charged: int, tokens: int, cap: int, allowance: int,
    staged: int, failed: bool, waiting: bool, served: bool, ahead: int }
  var s: State
  pure val backlog = 17
  action init = s' = { pending: backlog, charged: 0, tokens: 0, cap: 0, allowance: 0,
    staged: 0, failed: false, waiting: false, served: false, ahead: 0 }
  val busy = s.cap > 0
  val safe = and {
    s.pending >= 0, s.pending + s.charged == backlog, s.tokens == s.charged * 1000,
    s.staged <= s.allowance, s.allowance <= s.cap, s.allowance <= s.pending,
    not(busy) implies s.staged == 0, s.ahead <= 1
  }
  val done = s.pending == 0 and s.served and not(busy)
  temporal progress = eventually(done)
  action beginWith(batch: int, remaining: int, honorWaiter: bool): bool = all {
    not(busy), s.pending > 0, not(honorWaiter) or not(s.waiting),
    val available = if (s.pending < remaining) s.pending else remaining
    s' = { ...s, cap: batch, allowance: if (batch < available) batch else available,
      ahead: s.ahead + (if (s.waiting) 1 else 0) }
  }
  action startBatch(batch: int, remaining: int): bool = beginWith(batch,remaining,true)
  action arrive = all {
    not(s.waiting), not(s.served),
    s' = { ...s, waiting: true, ahead: if (busy) 1 else 0 }
  }
  action serve = all {
    s.waiting, not(busy), s' = { ...s, waiting: false, served: true }
  }
  action write = all {
    s.staged < s.allowance, s' = { ...s, staged: s.staged + 1 }
  }
  action rollbackWith(leak: bool): bool = all {
    busy, not(s.failed),
    s' = { ...s, cap: 0, staged: 0, allowance: 0, failed: true,
      charged: s.charged + (if (leak) s.staged else 0) }
  }
  action rollback = rollbackWith(false)
  action commit = all {
    busy, s.staged == s.allowance,
    s' = { ...s, cap: 0, allowance: 0, staged: 0,
      pending: s.pending - s.staged, charged: s.charged + s.staged,
      tokens: s.tokens + 1000 * s.staged }
  }
  action chooseBatch = {
    nondet batch = Set(2,4,8,16).oneOf()
    nondet remaining = Set(1,64).oneOf()
    startBatch(batch,remaining)
  }
  action idleStep = all { done, s' = s }
  action step = any { chooseBatch, arrive, serve, write, rollback, commit, idleStep }
}
