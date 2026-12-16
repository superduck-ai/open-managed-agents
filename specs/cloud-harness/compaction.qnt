module compaction {
  type State = { phase: str, history: int, epoch: int, snapshot: int -> int,
    drafts: Set[int], summary: int, covered: int, writes: int, queued: bool, appended: bool }
  var s: State
  action init = s' = { phase: "pending", history: 1, epoch: 0, snapshot: Map(1 -> 0, 2 -> 0),
    drafts: Set(), summary: 0, covered: 0, writes: 0, queued: false, appended: false }
  val done = Set("completed", "failed").contains(s.phase) and not(s.queued) and s.drafts == Set()
  val safe = and {
    s.covered == s.summary, s.writes <= 1, s.covered != 1,
    s.appended implies s.history > s.covered,
    s.phase == "continuation" implies s.writes == 1
  }
  temporal progress = eventually(done)

  action toolResult = all {
    s.history == 1, s.phase == "pending", s' = { ...s, history: 2 }
  }
  action takeSnapshot(checkPair: bool): bool = all {
    not(checkPair) or s.history >= 2,
    s.phase == "pending", s.epoch < 2,
    s' = { ...s, phase: "running", epoch: s.epoch + 1,
      snapshot: s.snapshot.set(s.epoch + 1, s.history), drafts: s.drafts.union(Set(s.epoch + 1)) }
  }
  action claim = takeSnapshot(true)
  action enqueue = all {
    not(s.queued), not(s.appended), s' = { ...s, queued: true }
  }
  action appendInput(gated: bool): bool = all {
    s.queued, not(gated) or Set("completed", "failed").contains(s.phase),
    s' = { ...s, history: s.history + 1, queued: false, appended: true }
  }
  action expire = all {
    s.phase == "running", s' = { ...s, phase: if (s.epoch == 1) "pending" else "failed" }
  }
  action save(e: int, fenced: bool, more: bool): bool = {
    val valid = not(fenced) or (s.phase == "running" and e == s.epoch)
    all {
      s.drafts.contains(e),
      s' = if (valid) { ...s, phase: if (more) "continuation" else "completed",
        drafts: s.drafts.exclude(Set(e)), summary: s.snapshot.get(e), covered: s.history, writes: s.writes + 1 }
        else { ...s, drafts: s.drafts.exclude(Set(e)) }
    }
  }
  action resume = all {
    s.phase == "continuation", s' = { ...s, phase: "completed" }
  }
  action saveContinue(e: int): bool = save(e, true, true)
  action saveFinal(e: int): bool = save(e, true, false)
  action idleStep = all { done, s' = s }
  action step = {
    nondet e = Set(1, 2).oneOf()
    any {
      toolResult, claim, enqueue, appendInput(true), expire, saveContinue(e), saveFinal(e),
      resume, idleStep
    }
  }
}
