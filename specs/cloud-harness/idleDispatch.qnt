module idleDispatch {
  type State = {
    idle: bool, scans: int, triggers: int, wakes: int, sent: Set[int],
    claimed: Set[int], extra: int, api: str, pulse: bool
  }
  var s: State
  pure val jobs = Set(1,2,3)
  action init = s' = {
    idle: false, scans: 0, triggers: 0, wakes: 0, sent: Set(),
    claimed: Set(), extra: 0, api: "ready", pulse: false
  }
  action commit(twice: bool, lost: bool): bool = all {
    not(s.idle),
    val n = if (lost) 0 else if (twice) 2 else 1
    s' = { ...s, idle: true, scans: n, triggers: n, wakes: if (lost) 0 else 1 }
  }
  action apiSend = all {
    s.api == "ready", s' = { ...s, api: "published", sent: s.sent.union(Set(3)) }
  }
  action apiCrash = all {
    Set("ready","published").contains(s.api), s' = { ...s, api: "dead" }
  }
  action mark = all {
    s.api == "published", s' = { ...s, api: "marked" }
  }
  action scan(global: bool, failed: bool): bool = all {
    s.scans > 0,
    val overlap = global and s.api != "marked" and not(s.claimed.contains(3))
    val batch = if (overlap) jobs else Set(1,2)
    s' = { ...s, scans: s.scans-1, extra: s.extra + (if (overlap and not(failed)) 1 else 0),
      sent: if (failed) s.sent else s.sent.union(batch) }
  }
  action maintain(i: int): bool = all {
    (i == 3 or s.idle), not(s.sent.contains(i)), s' = { ...s, sent: s.sent.union(Set(i)) }
  }
  action claim(i: int): bool = all {
    s.sent.contains(i), not(s.claimed.contains(i)), s' = { ...s, claimed: s.claimed.union(Set(i)) }
  }
  action step = any {
    commit(false,false), commit(false,true), apiSend, mark, apiCrash,
    scan(false,true), scan(false,false),
    { nondet i = jobs.oneOf()
      any { maintain(i), claim(i) } },
    all { s.claimed == jobs, s' = { ...s, pulse: not(s.pulse) } }
  }
  val safe = and {
    s.triggers <= 1, s.triggers == s.wakes, s.extra == 0,
    not(s.idle) implies s.sent.intersect(Set(1,2)) == Set(),
    s.claimed.subseteq(s.sent)
  }
  temporal progress = eventually(s.claimed == jobs)
}
