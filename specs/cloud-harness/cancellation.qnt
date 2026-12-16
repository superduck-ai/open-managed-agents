module cancellation {
  type State = { session: str, turn: str, tool: str, control: str,
    ticket: bool, wake: bool, commits: int, interrupted: bool }
  var s: State
  action init = s' = { session: "active", turn: "running", tool: "queued",
    control: "none", ticket: false, wake: false, commits: 0, interrupted: false }
  val active = s.session == "active" and not(s.interrupted)
  val terminal = Set("completed", "interrupted").contains(s.turn)
  val done = terminal and s.tool != "cancel_requested" and not(s.ticket) and not(s.wake) and s.control != "sent"
  val safe = and {
    s.interrupted implies (s.turn == "interrupted" and s.commits == 0),
    s.session != "active" implies terminal,
    s.commits <= 1, s.turn == "completed" implies s.tool == "finished"
  }
  temporal progress = eventually(done)

  action dispatch = all {
    active, s.tool == "queued",
    s' = { ...s, tool: "running", turn: "waiting" }
  }
  action toolReply = all {
    s.tool == "running" or s.tool == "cancel_requested",
    s' = { ...s, tool: if (active) "finished" else "cancelled", wake: active }
  }
  action resume(fenced: bool): bool = all {
    s.wake, s' = { ...s, wake: false, turn: if (active or not(fenced)) "running" else s.turn }
  }
  action prepare = all {
    active, s.turn == "running", s.tool == "finished", not(s.ticket),
    s' = { ...s, ticket: true }
  }
  action commit(fenced: bool): bool = {
    val valid = active or not(fenced)
    all {
      s.ticket,
      s' = { ...s, ticket: false, turn: if (valid) "completed" else s.turn,
        commits: if (valid) s.commits + 1 else s.commits }
    }
  }
  action interrupt = all {
    not(terminal),
    s' = { ...s, interrupted: true, turn: "interrupted", control: "sent",
      tool: if (s.tool == "running") "cancel_requested" else if (s.tool == "queued") "cancelled" else s.tool }
  }
  action signal(delivered: bool): bool = all {
    s.control == "sent", s' = { ...s, control: if (delivered) "received" else "lost",
      ticket: s.ticket and not(delivered) }
  }
  action closeSession(state: str): bool = all {
    terminal, s.session == "active", s' = { ...s, session: state }
  }
  action deliverSignal = signal(true)
  action loseSignal = signal(false)
  action archive = closeSession("archived")
  action terminate = closeSession("terminated")
  action deleteSession = closeSession("deleted")
  action idleStep = all { done, s' = s }
  action step = any {
    dispatch, toolReply, resume(true), prepare, commit(true), interrupt, deliverSignal, loseSignal,
    archive, terminate, deleteSession,
    idleStep
  }
}
