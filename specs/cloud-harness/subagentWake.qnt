module subagentWake {
  type State = { phase: str, child: str, tool: bool, inline: bool, pending: str, sent: str,
    retry: bool, late: bool, stalePark: bool, resumed: int }
  var s: State
  action init = s' = { phase: "running", child: "running", tool: false, inline: false,
    pending: "", sent: "", retry: false, late: false, stalePark: false, resumed: 0 }
  val joined = s.tool and Set("reported", "failed", "rejected").contains(s.child)
  val ready = s.phase == "ready"
  val cancelled = s.phase == "interrupted"
  val done = cancelled or s.phase == "model"
  val safe = and {
    (ready or s.phase == "model") implies joined,
    joined implies (ready or done),
    ready implies (s.pending != "" or s.sent != "" or s.inline),
    s.pending != "" implies (ready and s.sent == ""),
    s.phase == "waitingChild" implies (s.tool and s.child == "running"),
    s.resumed <= 1, (s.resumed == 1) == (s.phase == "model"),
    cancelled implies (s.pending == "" and s.child != "running")
  }
  temporal progress = eventually(done)
  action park = all {
    s.phase == "running", s' = { ...s, phase: "waitingTool" }
  }
  action settleChild(result: str, wake: bool): bool = all {
    s.child == "running", not(cancelled),
    s' = { ...s, child: result, phase: if (s.tool) "ready" else s.phase,
      pending: if (s.tool and wake) "subagent_result" else "" }
  }
  action report = settleChild("reported", true)
  action reject = settleChild("rejected", true)
  action failChild = settleChild("failed", true)
  action settleTool = all {
    not(s.tool), not(cancelled),
    s' = { ...s, tool: true, inline: s.phase == "running" and s.child != "running", phase: if (s.child == "running") "waitingChild" else "ready",
      pending: if (s.child != "running" and s.phase == "waitingTool") "tool_result" else "" }
  }
  action retryTool = all {
    s.tool, not(s.retry), s' = { ...s, retry: true }
  }
  action latePark = all {
    s.tool, not(s.stalePark), s' = { ...s, stalePark: true }
  }
  action publish = all {
    s.pending != "", s' = { ...s, sent: s.pending, pending: "" }
  }
  action resume = all {
    ready, s.pending == "", s' = { ...s, phase: "model", resumed: 1 }
  }
  action duplicateWith(fenced: bool): bool = all {
    s.phase == "model", not(s.late),
    s' = { ...s, late: true, resumed: if (fenced) s.resumed else s.resumed + 1 }
  }
  action duplicate = duplicateWith(true)
  action interrupt = all {
    not(done), s' = { ...s, phase: "interrupted", pending: "",
      child: if (s.child == "running") "interrupted" else s.child }
  }
  action lateResult = all {
    cancelled, not(s.late), s' = { ...s, late: true }
  }
  action idleStep = all { done, s' = s }
  action step = any { park, report, reject, failChild, settleTool, retryTool, latePark,
    publish, resume, duplicate, interrupt, lateResult, idleStep }
}
