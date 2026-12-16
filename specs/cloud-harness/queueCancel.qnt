module queueCancel {
  type State = { first: str, second: str, dispatch: int, ticket: bool,
    replay: bool, snapshot: bool, interrupts: int, replies: int, idle: int, status: str }
  var s: State
  action init = s' = { first: "queued", second: "queued", dispatch: 1,
    ticket: false, replay: false, snapshot: false, interrupts: 0, replies: 0, idle: 0, status: "running" }
  pure def terminal(p: str): bool = p == "completed" or p == "interrupted"
  val front = if (not(terminal(s.first))) 1 else if (not(terminal(s.second))) 2 else 0
  val done = front == 0 and not(s.ticket or s.replay or s.snapshot)
  val safe = and {
    s.second == "queued" or terminal(s.first),
    s.dispatch == (if (s.first == "queued") 1 else if (front == 2 and s.second == "queued") 2 else 0),
    (s.status == "idle") == (front == 0),
    s.idle == s.interrupts + (if (s.second == "completed") 1 else 0),
    s.replies == (if (s.first == "completed") 1 else 0) + (if (s.second == "completed") 1 else 0),
    s.interrupts == (if (s.first == "interrupted") 1 else 0) + (if (s.second == "interrupted") 1 else 0)
  }
  temporal progress = eventually(done)
  action scan = all {
    s.dispatch == 1, not(s.snapshot), s' = { ...s, snapshot: true }
  }
  action publish = all {
    s.snapshot,
    s' = { ...s, snapshot: false, replay: true,
      first: if (front == 1) "published" else s.first, dispatch: if (front == 1) 0 else s.dispatch }
  }
  action claim = all {
    s.first == "published", s' = { ...s, first: "running", ticket: true }
  }
  action interrupt = all {
    front != 0, s.interrupts == 0,
    s' = if (front == 1) { ...s, first: "interrupted", dispatch: 2, idle: s.idle + 1, interrupts: 1 }
         else { ...s, second: "interrupted", dispatch: 0, idle: s.idle + 1, interrupts: 1, status: "idle" }
  }
  action writeFirst(fenced: bool): bool = all {
    s.ticket,
    s' = if (s.first == "running" or not(fenced))
      { ...s, first: "completed", replies: s.replies + 1, ticket: false, dispatch: 2 }
      else { ...s, ticket: false }
  }
  action commit = writeFirst(true)
  action deliverOld(fenced: bool): bool = all {
    s.replay, terminal(s.first),
    s' = { ...s, replay: false, first: if (fenced) s.first else "running" }
  }
  action redeliver = deliverOld(true)
  action rescan = all {
    s.dispatch == 2, s' = { ...s, dispatch: 0, second: "published" }
  }
  action claimNext = all {
    s.second == "published", s' = { ...s, second: "running" }
  }
  action finishNext = all {
    s.second == "running", s' = { ...s, second: "completed", idle: s.idle + 1, replies: s.replies + 1, status: "idle" }
  }
  action idleStep = all { done, s' = s }
  action step = any { scan, publish, claim, interrupt, commit, redeliver, rescan, claimNext, finishNext, idleStep }
}
