module pendingCosts {
  type State = { a: int, b: int, paidA: int, paidB: int, due: int, unknown: int,
    amount: int, replayed: bool, aborted: bool, checked: bool, bypass: bool }
  var s: State
  action init = s' = { a: 0, b: 0, paidA: 0, paidB: 0, due: 0, unknown: 0,
    amount: 0, replayed: false, aborted: false, checked: false, bypass: false }
  val aDue = s.a > s.paidA
  val bDue = s.b != s.paidB
  val aCost = if (aDue) s.a else 0
  val bCost = if (bDue and s.b > 0) s.b else 0
  val paid = s.paidA + s.paidB
  val exact = s.a + (if (s.b > 0) s.b else 0)
  val safe = and {
    s.due == (if (aDue) 1 else 0) + (if (bDue) 1 else 0),
    s.unknown == (if (s.b < 0) 1 else 0),
    s.amount == aCost + bCost, paid <= exact, paid + s.amount >= exact,
    Set(0,2,4).contains(s.a), not(s.bypass)
  }
  val done = s.paidA == 4 and s.paidB == 3 and s.checked and s.replayed and s.aborted
  temporal progress = eventually(done)
  action partial = all { s.a == 0, s' = { ...s, a: 2, due: s.due+1, amount: s.amount+2 } }
  action finishWith(replace: bool, snapshot: bool): bool = all {
    s.a < 4,
    val cost = if (snapshot) 4 else 6
    s' = { ...s, a: cost, due: s.due + (if (aDue) 0 else 1),
      amount: s.amount + cost - (if (replace) aCost else 0) }
  }
  action finish = finishWith(true,true)
  action unpriced = all { s.b == 0, s' = { ...s, b: -1, due: s.due+1, unknown: 1 } }
  action price = all { s.b < 0, s' = { ...s, b: 3, unknown: 0, amount: s.amount+3 } }
  action bindA = all { aDue, s' = { ...s, paidA: s.a, due: s.due-1, amount: s.amount-s.a } }
  action bindB = all { s.b == 3, bDue, s' = { ...s, paidB: 3, due: s.due-1, amount: s.amount-3 } }
  action replayWith(guard: bool): bool = all {
    s.a == 4, not(s.replayed),
    s' = { ...s, replayed: true, amount: s.amount + (if (guard) 0 else 4) }
  }
  action replay = replayWith(true)
  action abort = all { not(s.aborted), s' = { ...s, aborted: true } }
  action gateWith(includeDue: bool): bool = all {
    not(s.checked),
    val fast = s.unknown == 0 and s.due != 1 and paid + (if (includeDue) s.amount else 0) < 7
    s' = { ...s, checked: true, bypass: fast and exact >= 7 }
  }
  action gate = gateWith(true)
  action idleStep = all { done, s' = s }
  action step = any { partial, finish, unpriced, price, bindA, bindB, replay, abort, gate, idleStep }
}
