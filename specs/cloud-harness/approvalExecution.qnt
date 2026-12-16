module approvalExecution {
  type State = { decision: str, offered: bool, snapshot: bool, call: str,
    cancelled: bool, ticket: bool, late: bool, next: bool }
  var s: State
  action init = s' = { decision: "", offered: false, snapshot: false, call: "none",
    cancelled: false, ticket: false, late: false, next: false }
  val authorized = s.decision == "allow" and not(s.cancelled)
  val active = Set("pending", "dispatched", "running").contains(s.call)
  val safe = and {
    s.offered implies authorized,
    active implies authorized,
    s.call != "none" implies s.decision == "allow",
    s.next implies s.cancelled,
    s.ticket implies Set("dispatched", "cancelled").contains(s.call)
  }
  val done = not(s.snapshot or s.ticket) and
    (s.call == "succeeded" or s.decision == "deny" or
      (s.cancelled and s.call != "cancel_requested" and not(active)))
  temporal progress = eventually(done)
  action grant = all {
    s.decision == "", not(s.cancelled),
    s' = { ...s, decision: "allow", offered: true }
  }
  action deny = all {
    s.decision == "", not(s.cancelled), s' = { ...s, decision: "deny" }
  }
  action staleChoice(fenced: bool): bool = all {
    not(s.late), s.cancelled or s.decision != "",
    s' = { ...s, late: true, offered: s.offered or not(fenced) }
  }
  action lateChoice = staleChoice(true)
  action inspect = all {
    s.offered, not(s.snapshot), s' = { ...s, snapshot: true }
  }
  action submit(check: bool): bool = all {
    s.snapshot, s' = { ...s, snapshot: false, offered: false,
      call: if (authorized or not(check)) "pending" else s.call }
  }
  action accept = submit(true)
  action claim = all {
    s.call == "pending", s' = { ...s, call: "dispatched", ticket: true }
  }
  action begin = all {
    s.ticket, s' = { ...s, ticket: false, call: if (s.cancelled) s.call else "running" }
  }
  action cancelBatch(allCalls: bool): bool = all {
    not(s.cancelled),
    s' = { ...s, cancelled: true, offered: false,
      call: if (not(allCalls) or not(active)) s.call
            else if (s.call == "running") "cancel_requested" else "cancelled" }
  }
  action interrupt = cancelBatch(true)
  action stop = all {
    s.call == "cancel_requested", s' = { ...s, call: "cancelled" }
  }
  action finish = all {
    Set("running", "cancel_requested").contains(s.call), s' = { ...s, call: "succeeded" }
  }
  action nextTurn = all {
    s.cancelled, not(s.next), not(s.late), s' = { ...s, next: true }
  }
  action idleStep = all { done, s' = s }
  action step = any { grant, deny, inspect, accept, claim, begin, interrupt, stop, finish,
    nextTurn, lateChoice, idleStep }
}
