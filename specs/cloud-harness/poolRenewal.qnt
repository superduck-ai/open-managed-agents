module poolRenewal {
  type Lease = { due: int, expires: int, beats: int, epoch: int }
  type State = { a: Lease, b: Lease, now: int, ready: int, stale: bool,
    cached: int, history: int, read: int, pending: bool, pulse: bool }
  var s: State
  pure def fresh(phase: int): Lease = { due: phase, expires: 30, beats: 0, epoch: 1 }
  action start(x: int, y: int, wait: int): bool = s' = {
    a: fresh(x), b: fresh(y), now: wait, ready: wait, stale: false,
    cached: 0, history: 1, read: -1, pending: true, pulse: false
  }
  action init = {
    nondet x = 2.to(5).oneOf()
    nondet y = 2.to(5).oneOf()
    nondet wait = Set(0, 5, 14, 26, 28, 29, 30, 31).oneOf()
    start(x, y, wait)
  }
  def due(l: Lease): bool = l.beats < 2 and l.due <= s.now
  def expired(l: Lease): bool = l.epoch == 1 and l.expires <= s.now and l.beats < 2
  action takeover(first: bool): bool = {
    val l = if (first) s.a else s.b
    val updated = { ...l, epoch: 2, expires: s.now + 30 }
    all {
      expired(l),
      s' = { ...s, a: if (first) updated else s.a, b: if (first) s.b else updated }
    }
  }
  action renewWith(first: bool, fence: bool): bool = {
    val l = if (first) s.a else s.b
    val end = s.now + 1
    val live = l.epoch == 1 and end < l.expires
    val accept = live or not(fence)
    val updated = if (accept)
      { ...l, due: if (l.due + 5 < end) end else l.due + 5, expires: l.due + 30, beats: l.beats + 1 }
      else { ...l, epoch: 2, beats: 2 }
    all {
      due(l),
      s' = { ...s, now: end, stale: s.stale or (accept and not(live)),
        a: if (first) updated else s.a, b: if (first) s.b else updated }
    }
  }
  action deferWarm = all { s.pending, s' = { ...s, pending: false } }
  action warm = all { s.pending, s' = { ...s, pending: false, now: s.now + 1, cached: s.history } }
  action loadWith(check: bool): bool = all {
    not(s.pending), s.read == -1,
    val refresh = check and s.cached != s.history
    s' = { ...s, read: if (refresh) s.history else s.cached, now: s.now + (if (refresh) 1 else 0),
      cached: if (refresh) s.history else s.cached }
  }
  val done = s.a.beats == 2 and s.b.beats == 2 and s.read == s.history
  action tick = all {
    not(due(s.a)), not(due(s.b)), s.a.beats < 2 or s.b.beats < 2,
    s' = { ...s, now: s.now + 1 }
  }
  action idle = all { done, s' = { ...s, pulse: not(s.pulse) } }
  action step = any { renewWith(true,true), renewWith(false,true), takeover(true), takeover(false),
    warm, deferWarm, loadWith(true), tick, idle }
  val safe = and {
    not(s.stale),
    s.read >= 0 implies s.read == s.history,
    s.ready <= 14 implies (s.a.epoch == 1 and s.b.epoch == 1)
  }
  temporal progress = eventually(done)
}
