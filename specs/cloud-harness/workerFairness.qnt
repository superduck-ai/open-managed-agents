module workerFairness {
  type State = {
    resumeSlot: int, turn: int, resume: int, resumeFirst: bool,
    lastSlot: int, repeated: bool, age: int, grant: int, pulse: bool
  }
  var s: State
  pure def fresh(slot: int, pulse: bool): State = {
    resumeSlot: slot, turn: 0, resume: 0, resumeFirst: false,
    lastSlot: 0, repeated: false, age: 0, grant: 0, pulse: pulse
  }
  action start(slot: int): bool = s' = fresh(slot,false)
  action init = {
    nondet slot = Set(0,1,2).oneOf()
    start(slot)
  }
  val safe = and {
    s.resume == 3 implies s.resumeSlot == 0,
    s.resume == 2 implies s.resumeSlot != 0,
    s.resumeFirst implies s.resume == 3,
    (s.grant == 2 or s.grant == 4) implies s.resumeSlot == s.lastSlot
  }
  temporal progress = always(eventually(s.age >= 5)) implies and {
    always(eventually(s.grant == 1)),
    always(eventually(s.grant == 2))
  }
  action releaseWith(slot: int, pollTurn: bool, pollResume: bool, stickyResume: bool, ahead: bool, gap: int): bool = all {
    not(s.repeated and slot == s.lastSlot),
    val turn = (s.turn > 0 or pollTurn) and gap != 1
    val resume = (s.resume > 0 or pollResume) and gap != 2
    val available = s.resumeSlot == 0 or s.resumeSlot == slot
    val reserved = resume and available
    val first = s.resumeFirst or (s.turn != 3 and s.resumeSlot == 0 and ahead)
    val giveResume = reserved and (not(turn) or first)
    val giveTurn = turn and not(giveResume)
    val sticky = not(giveResume or giveTurn) and stickyResume and available
    val nextResume = if (giveResume or sticky) slot else if (available) 0 else s.resumeSlot
    s' = {
      resumeSlot: nextResume,
      turn: if (giveTurn) 0 else if (turn) 3 else 1,
      resume: if (giveResume) 0 else if (reserved) 3 else if (resume) 2 else 1,
      resumeFirst: reserved and not(giveResume),
      lastSlot: slot, repeated: slot == s.lastSlot,
      age: if (s.age < 5) s.age+1 else 5,
      grant: if (giveTurn) 1 else if (giveResume) 2 else if (sticky) 4 else 3,
      pulse: not(s.pulse)
    }
  }
  action release = {
    nondet slot = Set(1,2).oneOf()
    nondet pollTurn = Set(true,false).oneOf()
    nondet pollResume = Set(true,false).oneOf()
    nondet stickyResume = Set(true,false).oneOf()
    nondet ahead = Set(true,false).oneOf()
    releaseWith(slot,pollTurn,pollResume,stickyResume,ahead,0)
  }
  action restartWith(minimum: int, slot: int): bool = all {
    s.age >= minimum,
    s' = fresh(slot,not(s.pulse))
  }
  action restart = {
    nondet slot = Set(0,1,2).oneOf()
    restartWith(1,slot)
  }
  action step = any { release, restart }
}
