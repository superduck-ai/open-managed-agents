module recoveryIsolation {
  type State = { damaged: Set[int], pending: Set[int], paid: Set[int], staged: Set[int], charges: int, reported: int,
    rotated: bool, repaired: bool, crashed: bool, checked: bool, admitted: bool }
  var s: State
  pure val attempts = Set(1,2,3,4)
  action seed(broken: Set[int]): bool = s' = { damaged: broken, pending: attempts, paid: Set(), staged: Set(), charges: 0, reported: 0,
    rotated: false, repaired: false, crashed: false, checked: false, admitted: false }
  action init = any { seed(Set(1)), seed(Set(1,2)) }
  val idle = s.staged == Set()
  val done = s.paid == attempts and s.checked
  val safe = and {
    s.paid.union(s.pending) == attempts, s.paid.intersect(s.pending) == Set(),
    s.charges == s.paid.size(), s.reported == s.charges, s.staged.subseteq(s.pending),
    not(s.repaired) implies s.damaged.subseteq(s.pending), not(s.admitted)
  }
  temporal progress = eventually(done)
  action stage = all {
    idle, s.pending != Set(), s.repaired or s.pending != s.damaged,
    s' = { ...s, staged: s.pending.intersect(if (s.rotated and not(s.repaired)) Set(3,4) else Set(1,2)) }
  }
  action abortWith(leak: bool): bool = all {
    not(idle), not(s.crashed),
    s' = { ...s, staged: Set(), crashed: true, charges: s.charges + (if (leak) s.staged.size() else 0) }
  }
  action commitWith(drop: bool, overreport: bool): bool = all {
    not(idle),
    val bad = if (s.repaired) Set() else s.staged.intersect(s.damaged)
    val good = s.staged.exclude(bad)
    s' = { ...s, staged: Set(), rotated: s.rotated or bad != Set(),
      pending: s.pending.exclude(if (drop) s.staged else good),
      reported: s.reported + (if (overreport) s.staged.size() else good.size()),
      paid: s.paid.union(good), charges: s.charges + good.size() }
  }
  action commit = commitWith(false, false)
  action repair = all {
    idle, not(s.repaired), s.pending == s.damaged, s' = { ...s, repaired: true }
  }
  action checkWith(includePending: bool): bool = all {
    idle, not(s.checked),
    s' = { ...s, checked: true, admitted: s.charges + (if (includePending) s.pending.size() else 0) < 4 }
  }
  action finish = all { done, s' = s }
  action step = any { stage, abortWith(false), commit, repair, checkWith(true), finish }
}
