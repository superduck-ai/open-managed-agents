module resumeFairness {
  pure val limit = 5
  pure val turnReserve = 1
  pure val resumesCap = 4
  pure val recoveryFloor = 1
  pure val recoveryHotCap = 2
  pure val minStreak = 2
  pure val maxStreak = 3

  type State = {
    turns: int, interactive: int, recovery: int,
    reservedKind: int,
    waitTurn: bool, waitInteractive: bool, waitRecovery: bool,
    hot: bool, interOnlyReleases: int,
    streak: int, lastTurnRelease: bool, repeated: bool, age: int,
    grant: int, directOvertake: bool, pulse: bool
  }
  var s: State

  action start(t: int, inter: int, rec: int): bool = s' = {
    turns: t, interactive: inter, recovery: rec,
    reservedKind: 0,
    waitTurn: true, waitInteractive: true, waitRecovery: true,
    hot: true, interOnlyReleases: 0,
    streak: 0, lastTurnRelease: false, repeated: false, age: 0,
    grant: 0, directOvertake: false, pulse: false
  }

  action startIdleInteractive(t: int, rec: int, hotWindow: bool): bool = s' = {
    turns: t, interactive: 0, recovery: rec,
    reservedKind: 0,
    waitTurn: false, waitInteractive: false, waitRecovery: true,
    hot: hotWindow, interOnlyReleases: 0,
    streak: 0, lastTurnRelease: false, repeated: false, age: 0,
    grant: 0, directOvertake: false, pulse: false
  }

  action init = any {
    start(1, 0, 4),
    start(1, 4, 0),
    start(1, 2, 2),
    start(2, 1, 2)
  }

  val resumes = s.interactive + s.recovery
  val quotaUsed = resumes + (if (s.reservedKind != 0) 1 else 0)
  val active = s.turns + resumes

  pure def recoveryCap(interActive: int, interWaiting: bool, isHot: bool): int = {
    if (interActive > 0 or interWaiting or isHot) recoveryHotCap else resumesCap
  }

  pure def lowEligible(activeRec: int, interActive: int, interWaiting: bool, isHot: bool): bool = {
    activeRec < recoveryCap(interActive, interWaiting, isHot)
  }

  pure def grantInteractive(activeRec: int, streak: int, lowElig: bool, enforceBound: bool): bool = {
    if (not(lowElig)) true
    else if (not(enforceBound)) true
    else if (streak >= maxStreak) false
    else if (activeRec < recoveryFloor and streak >= minStreak) false
    else true
  }

  pure def bumpStreak(streak: int, enforceBound: bool): int = {
    if (not(enforceBound)) streak + 1
    else if (streak < maxStreak) streak + 1
    else maxStreak
  }

  val safe = and {
    s.turns >= 0, s.interactive >= 0, s.recovery >= 0,
    active <= limit,
    resumes <= resumesCap,
    quotaUsed <= resumesCap,
    not(s.directOvertake),
    s.streak >= 0, s.streak <= maxStreak
  }

  temporal progress = always(eventually(s.age >= 4)) implies and {
    always(eventually(s.grant == 1)),
    always(eventually(s.grant == 2)),
    always(eventually(s.grant == 3))
  }

  action releaseResumeWith(fromInteractive: bool, wantTurn: bool, wantInter: bool, wantRec: bool,
      directInter: bool, turnAhead: bool, fifoOnly: bool, enforceBound: bool): bool = all {
    not(s.repeated and not(s.lastTurnRelease)),
    not(fromInteractive and s.recovery > 0 and s.interOnlyReleases >= 3),
    if (fromInteractive) s.interactive > 0 else s.recovery > 0,
    val baseInter = if (fromInteractive) s.interactive - 1 else s.interactive
    val baseRec = if (fromInteractive) s.recovery else s.recovery - 1
    val turnWait = s.waitTurn or wantTurn
    val interWait = s.waitInteractive or wantInter
    val recWait = s.waitRecovery or wantRec
    val nextHot = s.hot or fromInteractive or baseInter > 0 or interWait or directInter
    val lowElig = recWait and (fifoOnly or lowEligible(baseRec, baseInter, interWait, nextHot))
    val canPickNewQuota = s.reservedKind == 0
    val pickInter = canPickNewQuota and (if (fifoOnly) (interWait and not(recWait))
      else (interWait and grantInteractive(baseRec, s.streak, lowElig, enforceBound)))
    val pickRec = canPickNewQuota and not(pickInter) and lowElig
    val candidate = if (s.reservedKind != 0) s.reservedKind else if (pickInter) 2 else if (pickRec) 3 else 0
    val resumeFirst = s.reservedKind != 0 or not(turnAhead)
    val giveTurn = turnWait and (candidate == 0 or not(resumeFirst))
    val giveInter = not(giveTurn) and candidate == 2
    val giveRec = not(giveTurn) and candidate == 3
    val nextReserved = if (giveTurn and candidate != 0) candidate else 0
    val directAdmit = not(giveTurn or giveInter or giveRec) and nextReserved == 0 and directInter and not(interWait or lowElig)
    val nextStreak = if (pickInter and recWait) bumpStreak(s.streak, enforceBound)
      else if (pickRec or (canPickNewQuota and not(recWait))) 0
      else s.streak
    s' = {
      turns: s.turns + (if (giveTurn) 1 else 0),
      interactive: baseInter + (if (giveInter or directAdmit) 1 else 0),
      recovery: baseRec + (if (giveRec) 1 else 0),
      reservedKind: nextReserved,
      waitTurn: turnWait and not(giveTurn),
      waitInteractive: interWait and not(pickInter) and not(s.reservedKind == 2 and giveInter),
      waitRecovery: recWait and not(pickRec) and not(s.reservedKind == 3 and giveRec),
      hot: nextHot,
      interOnlyReleases: if (fromInteractive and baseRec > 0) s.interOnlyReleases + 1 else 0,
      streak: nextStreak,
      lastTurnRelease: false,
      repeated: not(s.lastTurnRelease),
      age: if (s.age < 4) s.age + 1 else 4,
      grant: if (giveTurn) 1 else if (giveInter) 2 else if (giveRec) 3 else if (directAdmit) 4 else 0,
      directOvertake: s.directOvertake or (directAdmit and (interWait or lowElig)),
      pulse: not(s.pulse)
    }
  }

  action releaseTurnSlot(wantTurn: bool, wantInter: bool, wantRec: bool): bool = all {
    not(s.repeated and s.lastTurnRelease),
    s.turns > 0,
    val baseTurns = s.turns - 1
    val turnWait = s.waitTurn or wantTurn
    val interWait = s.waitInteractive or wantInter
    val recWait = s.waitRecovery or wantRec
    val nextHot = s.hot or s.interactive > 0 or interWait
    val lowElig = recWait and lowEligible(s.recovery, s.interactive, interWait, nextHot)
    val canPickNewQuota = s.reservedKind == 0 and resumes < resumesCap
    val pickInter = canPickNewQuota and interWait and grantInteractive(s.recovery, s.streak, lowElig, true)
    val pickRec = canPickNewQuota and not(pickInter) and lowElig
    val candidate = if (s.reservedKind != 0) s.reservedKind else if (pickInter) 2 else if (pickRec) 3 else 0
    val resumeFirst = s.reservedKind != 0
    val giveInter = resumeFirst and candidate == 2
    val giveRec = resumeFirst and candidate == 3
    val giveTurn = not(giveInter or giveRec) and turnWait
    val fallbackInter = not(giveTurn or giveInter or giveRec) and candidate == 2
    val fallbackRec = not(giveTurn or giveInter or giveRec) and candidate == 3
    val admitInter = giveInter or fallbackInter
    val admitRec = giveRec or fallbackRec
    val nextReserved = if (giveTurn and candidate != 0) candidate else 0
    val nextStreak = if (pickInter and recWait) bumpStreak(s.streak, true)
      else if (pickRec or (canPickNewQuota and not(recWait))) 0
      else s.streak
    s' = {
      turns: baseTurns + (if (giveTurn) 1 else 0),
      interactive: s.interactive + (if (admitInter) 1 else 0),
      recovery: s.recovery + (if (admitRec) 1 else 0),
      reservedKind: nextReserved,
      waitTurn: turnWait and not(giveTurn),
      waitInteractive: interWait and not(pickInter) and not(s.reservedKind == 2 and admitInter),
      waitRecovery: recWait and not(pickRec) and not(s.reservedKind == 3 and admitRec),
      hot: nextHot,
      interOnlyReleases: s.interOnlyReleases,
      streak: nextStreak,
      lastTurnRelease: true,
      repeated: s.lastTurnRelease,
      age: if (s.age < 4) s.age + 1 else 4,
      grant: if (giveTurn) 1 else if (admitInter) 2 else if (admitRec) 3 else 0,
      directOvertake: s.directOvertake,
      pulse: not(s.pulse)
    }
  }

  action cooldownAndExpandRecovery(keepWaiting: bool): bool = all {
    s.interactive == 0,
    not(s.waitInteractive),
    s.reservedKind != 2,
    val admit = s.waitRecovery and active < limit and quotaUsed < resumesCap
    s' = {
      ...s,
      recovery: s.recovery + (if (admit) 1 else 0),
      waitRecovery: if (admit) keepWaiting else s.waitRecovery,
      hot: false,
      grant: if (admit) 3 else 0,
      pulse: not(s.pulse)
    }
  }

  action admitReservedTurn: bool = all {
    active < limit,
    s.waitTurn,
    s' = {
      ...s,
      turns: s.turns + 1,
      waitTurn: true,
      grant: 1,
      pulse: not(s.pulse)
    }
  }

  action resetRepeat: bool = s' = { ...s, repeated: false, interOnlyReleases: 0 }

  action step = any {
    admitReservedTurn,
    releaseTurnSlot(true, true, true),
    {
      nondet fromInter = Set(true, false).oneOf()
      nondet direct = Set(true, false).oneOf()
      nondet turnAhead = Set(true, false).oneOf()
      releaseResumeWith(fromInter, true, true, true, direct, turnAhead, false, true)
    }
  }
}
