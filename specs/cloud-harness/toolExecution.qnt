module toolExecution {
  type State = {
    call: str, acked: bool, worker: bool, effects: int, inFlight: bool, reply: bool,
    events: int, settled: int, fault: bool, audit: bool, conflict: bool, oauth: str
  }
  var s: State
  action init = s' = { call: "queued", acked: false, worker: false, effects: 0,
    inFlight: false, reply: false, events: 0, settled: 0, fault: true, audit: false, conflict: false, oauth: "none" }

  val terminal = Set("succeeded", "lost", "cancelled", "failed").contains(s.call)
  val done = terminal and s.acked and s.settled == 1 and s.events == 0 and s.oauth != "waiting"
  val safe = and {
    s.conflict implies s.audit, s.audit implies s.call == "lost", s.oauth == "returned" implies s.audit,
    s.inFlight implies (s.worker and not(s.reply)), s.reply implies s.worker,
    s.effects <= 1, s.settled <= 1, s.acked implies s.call != "queued",
    s.settled > 0 implies terminal, s.call == "succeeded" implies s.effects == 1
  }
  temporal progress = eventually(done)

  action accept = all {
    s.call == "queued", s' = { ...s, call: "pending" }
  }
  action ack(fenced: bool): bool = all {
    not(s.acked), not(fenced) or s.call != "queued", s' = { ...s, acked: true }
  }
  action dispatch = all {
    s.call == "pending", s' = { ...s, call: "dispatched", worker: true }
  }
  action begin = all {
    s.call == "dispatched", s.worker, s' = { ...s, call: "running" }
  }
  action execute = all {
    s.call == "running", s.worker, not(s.reply), not(s.inFlight), s.oauth == "none",
    s' = { ...s, effects: s.effects + 1, inFlight: true }
  }
  action receive = all {
    s.inFlight, s.worker, s' = { ...s, inFlight: false, reply: true }
  }
  action persist = all {
    s.call == "running", s.reply, s.worker,
    s' = { ...s, call: "finalizing", worker: false, reply: false }
  }
  action finalize(success: bool): bool = all {
    s.call == "finalizing",
    s' = { ...s, call: if (success) "succeeded" else "failed" }
  }
  action crash = all {
    s.worker, s.fault, s' = { ...s, worker: false, inFlight: false, reply: false, fault: false }
  }
  action recover(replayUnknown: bool): bool = all {
    not(s.worker), Set("running", "dispatched", "cancel_requested").contains(s.call),
    s' = { ...s, call: if (s.call == "dispatched" or replayUnknown) "pending" else "lost" }
  }
  action waitOAuth = all {
    s.call == "running", s.worker, s.effects == 0, s.fault, s.oauth == "none",
    s' = { ...s, oauth: "waiting" }
  }
  action lateResult = all {
    s.call == "lost", not(s.audit), s.effects == 1 or s.oauth == "waiting",
    s' = { ...s, audit: true }
  }
  action conflictWith(preserve: bool): bool = all {
    s.audit, not(s.conflict),
    s' = { ...s, conflict: true, audit: preserve }
  }
  action conflictAudit = conflictWith(true)
  action resumeWith(preserve: bool): bool = all {
    s.oauth == "waiting", s.call == "lost", s.audit,
    s' = { ...s, oauth: "returned", audit: preserve }
  }
  action resumeOAuth = resumeWith(true)
  action requestCancel = all {
    s.call == "running", s.oauth == "none", s' = { ...s, call: "cancel_requested" }
  }
  action stopped = all {
    s.call == "cancel_requested", s.worker, s' = { ...s, call: "cancelled", worker: false, inFlight: false, reply: false }
  }
  action publish = all {
    terminal, s.events == 0, s.settled == 0, s' = { ...s, events: 1 }
  }
  action duplicate = all {
    s.events == 1, s.fault, s' = { ...s, fault: false, events: 2 }
  }
  action consume = all {
    s.events > 0,
    s' = { ...s, events: s.events - 1, settled: if (s.settled == 0) s.settled + 1 else s.settled }
  }
  action succeedCall = finalize(true)
  action failCall = finalize(false)
  action idleStep = all { done, s' = s }
  action step = any {
    accept, ack(true), dispatch, begin, execute, receive, persist, succeedCall, failCall,
    crash, recover(false), waitOAuth, lateResult, conflictAudit, resumeOAuth, requestCancel, stopped, publish, duplicate, consume, idleStep
  }
}
