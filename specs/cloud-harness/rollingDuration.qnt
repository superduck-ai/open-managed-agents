module rollingDuration {
  type State = {
    gap: int, service: int, remaining: int, window: int, handoffs: int,
    interrupted: bool, pulse: bool
  }
  var s: State
  action setup(service: int, window: int, gap: int): bool = s' = {
    gap: gap,
    service: service, remaining: service, window: window,
    handoffs: 0, interrupted: false, pulse: false
  }
  action init = {
    nondet service = Set(1,5,30).oneOf()
    nondet gap = Set(11,36).oneOf()
    nondet window = 1.to(gap+6).oneOf()
    setup(service,window,gap)
  }
  val done = s.remaining == 0
  action interval(target: bool, wait: int): bool = all {
    not(done), wait < s.window,
    val budget = s.window - wait
    val finished = s.remaining <= budget
    val retry = target and not(finished)
    s' = {
      ...s, window: s.gap, pulse: not(s.pulse), interrupted: retry,
      remaining: if (finished) 0 else if (retry) s.service else s.remaining - budget,
      handoffs: if (retry and s.handoffs < 4) s.handoffs + 1 else s.handoffs
    }
  }
  action advance = {
    nondet target = Set(true,false).oneOf()
    nondet wait = Set(0,1,2,3,4,5).oneOf()
    all { s.interrupted or wait == 0, interval(target,wait) }
  }
  action step = any { advance, all { done, s' = s } }
  val safe = and {
    s.remaining >= 0, s.remaining <= s.service,
    s.interrupted implies s.remaining == s.service,
    s.service == 1 implies s.handoffs == 0,
    (s.service == 5 or s.gap == 36) implies s.handoffs <= 1
  }
  temporal progress = and {
    eventually(always(not(s.interrupted))) implies eventually(done),
    (s.service <= 5 or s.gap == 36) implies eventually(done)
  }
}
