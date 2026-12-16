module metering {
  type State = { phase: str, source: str, rolledBack: bool, duplicate: bool, raised: bool,
    denied: bool, starts: int, ends: int, records: int, cents: int, budgetCents: int }
  var s: State
  action init = s' = { phase: "running", source: "", rolledBack: false, duplicate: false,
    raised: false, denied: false, starts: 1, ends: 0, records: 0, cents: 0, budgetCents: 0 }
  val done = s.phase == "completed"
  val firstCost = if (s.source == "premium") 100 else if (s.source == "free") 0 else 1
  val safe = and {
    s.starts <= 2, s.ends <= s.starts, s.records == s.ends,
    s.cents == s.budgetCents,
    s.cents == (if (s.ends == 0) 0 else firstCost + s.ends - 1),
    s.starts == 2 implies (s.raised or firstCost < 50),
    done implies s.ends == 2
  }
  temporal progress = eventually(done)
  action rollback = all {
    s.ends == 0, not(s.rolledBack), s' = { ...s, rolledBack: true }
  }
  action settle(source: str, cost: int, projected: int): bool = all {
    s.ends == 0, s' = { ...s, source: source, phase: "pending", ends: 1, records: 1,
      cents: cost, budgetCents: projected }
  }
  action premium = settle("premium", 100, 100)
  action free = settle("free", 0, 0)
  action standard = settle("standard", 1, 1)
  action repeatWith(delta: int): bool = all {
    s.ends > 0, not(s.duplicate), s' = { ...s, duplicate: true, records: s.records + delta }
  }
  action duplicate = repeatWith(0)
  action raiseLimit = all {
    s.ends == 1, s.starts == 1, not(s.raised), s' = { ...s, raised: true }
  }
  action retryWith(check: bool): bool = {
    val denied = check and not(s.raised) and s.budgetCents >= 50
    all {
      s.phase == "pending",
      s' = { ...s, phase: if (denied) "blocked" else "running", denied: denied,
        starts: if (denied) 1 else 2 }
    }
  }
  action retry = retryWith(true)
  action resume = all {
    s.phase == "blocked", s.raised, s' = { ...s, phase: "running", starts: 2 }
  }
  action finish = all {
    s.starts == 2, s.ends == 1,
    s' = { ...s, phase: "completed", ends: 2, records: 2, cents: s.cents + 1, budgetCents: s.budgetCents + 1 }
  }
  action idleStep = all { done, s' = s }
  action step = any { rollback, premium, free, standard, duplicate, raiseLimit, retry, resume, finish, idleStep }
}
