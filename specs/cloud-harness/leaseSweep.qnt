module leaseSweep {
  type State = {
    expired: int, locked: int, wakes: int, published: int,
    recovered: int, sent: int, tick: int, phase: str, aborted: bool, failed: bool
  }
  var s: State
  pure val batch = 64
  pure val batches = 8
  pure val total = batch * batches + 1
  pure def take(n: int): int = if (n < batch) n else batch
  action start(held: int): bool = s' = {
    expired: total, locked: held, wakes: 0, published: 0, recovered: 0, sent: 0,
    tick: 1, phase: "recover", aborted: false, failed: false }
  action init = {
    nondet held = Set(0,1,65,513).oneOf()
    start(held)
  }
  val done = s.published == total
  val safe = and {
    s.expired >= s.locked, s.wakes >= 0, s.expired + s.wakes + s.published == total,
    s.recovered <= batches, s.sent <= batches, s.tick <= 5
  }
  temporal progress = eventually(done)
  action unlock = all { s.locked > 0, s' = { ...s, locked: 0 } }
  action recoverWith(atomicWake: bool, bounded: bool): bool = all {
    s.phase == "recover",
    val n = take(s.expired - s.locked)
    s' = { ...s, expired: s.expired - n, wakes: if (atomicWake) s.wakes + n else s.wakes,
      recovered: s.recovered+1,
      phase: if (n < batch or (bounded and s.recovered+1 == batches)) "publish" else "recover" }
  }
  action recover = recoverWith(true,true)
  action rollback = all {
    s.phase == "recover", not(s.aborted),
    s' = { ...s, aborted: true, phase: "publish" }
  }
  action send = all {
    s.phase == "publish",
    val n = take(s.wakes)
    s' = { ...s, published: s.published + n, wakes: s.wakes - n, sent: s.sent+1,
      phase: if (n < batch or s.sent+1 == batches) "wait" else "publish" }
  }
  action noProgressWith(stop: bool): bool = all {
    s.phase == "publish", s.wakes > 0, not(s.failed) or not(stop),
    s' = { ...s, failed: true, phase: "wait" }
  }
  action noProgress = noProgressWith(true)
  action nextTick = all {
    s.phase == "wait", not(done),
    s' = { ...s, recovered: 0, sent: 0, tick: s.tick+1, locked: 0, phase: "recover" }
  }
  action idle = all { done, s' = s }
  action step = any { unlock, recover, rollback, send, noProgress, nextTick, idle }
}
