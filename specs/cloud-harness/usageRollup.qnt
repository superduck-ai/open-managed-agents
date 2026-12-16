module usageRollup {
  type State = { start: bool, ends: int, removed: bool, revised: bool,
    warm: bool, tokens: int, elapsed: int, cost: int, replayed: bool }
  var s: State
  action init = s' = { start: false, ends: 0, removed: false, revised: false,
    warm: true, tokens: 0, elapsed: 0, cost: 0, replayed: false }
  val live = s.ends - (if (s.removed) 1 else 0)
  val duration = if (not(s.start)) 0 else if (s.revised) 1 else 2
  val safe = not(s.warm) or (s.tokens == live * 9 and s.elapsed == live * duration and s.cost == live)
  val done = s.start and s.ends == 2 and s.removed and s.revised and s.replayed and s.warm
  temporal progress = eventually(done)
  action beginWith(invalidate: bool): bool = all {
    not(s.start),
    s' = { ...s, start: true, warm: s.warm and (live == 0 or not(invalidate)) }
  }
  action begin = beginWith(true)
  action appendEnd = all {
    s.ends < 2,
    s' = { ...s, ends: s.ends + 1, tokens: s.tokens + 9, elapsed: s.elapsed + duration, cost: s.cost + 1 }
  }
  action replayWith(dedup: bool): bool = all {
    s.ends > 0, not(s.replayed),
    s' = { ...s, replayed: true, tokens: s.tokens + (if (dedup) 0 else 9) }
  }
  action replay = replayWith(true)
  action revise = all { s.start, not(s.revised), s' = { ...s, revised: true, warm: false } }
  action removeEnd = all { live > 0, not(s.removed), s' = { ...s, removed: true, warm: false } }
  action rebuildWith(keepCost: bool): bool = all {
    not(s.warm),
    s' = { ...s, warm: true, tokens: live * 9, elapsed: live * duration, cost: if (keepCost) live else 0 }
  }
  action rebuild = rebuildWith(true)
  action idleStep = all { done, s' = s }
  action step = any { begin, appendEnd, replay, revise, removeEnd, rebuild, idleStep }
}
