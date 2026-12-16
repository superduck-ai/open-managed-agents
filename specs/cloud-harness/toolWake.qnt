module toolWake {
  pure val tools = Set("A", "C")
  type State = {
    inspected: Set[str], stored: Set[str], acked: Set[str],
    phase: str, pending: str, published: Set[str], retries: int
  }
  var s: State

  action init = s' = {
    inspected: Set(), stored: Set(), acked: Set(),
    phase: "waitingA", pending: "", published: Set(), retries: 1
  }

  val done = s.phase == "model" and s.acked == tools
  val ackAfterResult = s.acked.subseteq(s.stored)
  val allResults = s.phase != "model" or s.stored == tools
  val wakePreserved = and {
    s.phase == "pendingB" implies (s.pending == "wakeB" or s.published.contains("wakeB")),
    s.phase == "pendingModel" implies (s.pending == "wakeModel" or s.published.contains("wakeModel"))
  }
  val safe = ackAfterResult and allResults and wakePreserved
  temporal progress = eventually(done)

  action inspect(id: str): bool = all {
    not(s.inspected.contains(id)), not(s.acked.contains(id)),
    s' = { ...s, inspected: s.inspected.union(Set(id)) }
  }

  action settle(id: str): bool = {
    val resumeB = id == "A" and s.phase == "waitingA"
    val wakeModel = id == "C" and s.phase == "waitingC"
    all {
      s.inspected.contains(id), not(s.stored.contains(id)),
      s' = { ...s, stored: s.stored.union(Set(id)),
             phase: if (resumeB) "pendingB" else if (wakeModel) "pendingModel" else s.phase,
             pending: if (resumeB) "wakeB" else if (wakeModel) "wakeModel" else s.pending }
    }
  }

  action publish = all {
    s.pending != "",
    s' = { ...s, published: s.published.union(Set(s.pending)), pending: "" }
  }

  action retry(id: str): bool = all {
    s.inspected.contains(id), not(s.acked.contains(id)), s.retries > 0,
    s' = { ...s, inspected: s.inspected.exclude(Set(id)), retries: s.retries - 1 }
  }

  action confirm(id: str, resend: bool): bool = {
    val ownWake = (id == "A" and s.pending == "wakeB") or
                  (id == "C" and s.pending == "wakeModel")
    val send = s.pending != "" and (ownWake or resend)
    s' = { ...s, acked: s.acked.union(Set(id)),
           published: if (send) s.published.union(Set(s.pending)) else s.published,
           pending: if (send) "" else s.pending }
  }

  action handle(id: str, legacy: bool): bool = all {
    not(s.acked.contains(id)),
    if (legacy and s.pending != "") confirm(id, true)
    else if (s.stored.contains(id)) confirm(id, not(s.inspected.contains(id)))
    else if (s.inspected.contains(id)) settle(id)
    else inspect(id)
  }

  action event(id: str): bool = handle(id, false)

  action runB = all {
    s.phase == "pendingB", s.published.contains("wakeB"),
    s' = { ...s, phase: if (s.stored.contains("C")) "model" else "waitingC" }
  }

  action resumeModel = all {
    s.phase == "pendingModel", s.published.contains("wakeModel"),
    s' = { ...s, phase: "model" }
  }

  action idleStep = all { done, s' = s }
  action step = {
    nondet id = tools.oneOf()
    any {
      event(id), retry(id), publish, runB, resumeModel,
      idleStep
    }
  }
}
