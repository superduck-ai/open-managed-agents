module affinityMigration {
  pure val maxTurns = 3
  pure val maxChurn = 3

  type WorkerState = { status: int, inc: int, busy: bool, pendingInc: int }

  type State = {
    w1: WorkerState, w2: WorkerState, w3: WorkerState,
    dirOwner: int, dirInc: int,
    turn: int, committedTurns: int, globalQueued: bool,
    leaseOwner: int, leaseEpoch: int, leaseTurn: int,
    churn: int, busyFlips: int, drainingClobber: bool, pulse: bool
  }
  var s: State

  pure def getW(st: State, id: int): WorkerState =
    if (id == 1) st.w1 else if (id == 2) st.w2 else st.w3

  pure def setW(st: State, id: int, w: WorkerState): State =
    if (id == 1) { ...st, w1: w }
    else if (id == 2) { ...st, w2: w }
    else { ...st, w3: w }

  pure def activeCount(st: State): int =
    (if (st.w1.status == 1) 1 else 0) +
    (if (st.w2.status == 1) 1 else 0) +
    (if (st.w3.status == 1) 1 else 0)

  pure def idleActiveCount(st: State): int =
    (if (st.w1.status == 1 and not(st.w1.busy)) 1 else 0) +
    (if (st.w2.status == 1 and not(st.w2.busy)) 1 else 0) +
    (if (st.w3.status == 1 and not(st.w3.busy)) 1 else 0)

  action start(w1s: int, w2s: int, w3s: int, dirW: int, dirI: int): bool = s' = {
    w1: { status: w1s, inc: if (w1s != 0) 1 else 0, busy: false, pendingInc: 0 },
    w2: { status: w2s, inc: if (w2s != 0) 1 else 0, busy: false, pendingInc: 0 },
    w3: { status: w3s, inc: if (w3s != 0) 1 else 0, busy: false, pendingInc: 0 },
    dirOwner: dirW, dirInc: dirI,
    turn: 1, committedTurns: 0, globalQueued: dirW == 0,
    leaseOwner: 0, leaseEpoch: 0, leaseTurn: 0,
    churn: 0, busyFlips: 0, drainingClobber: false, pulse: false
  }

  action init = any {
    start(1, 1, 0, 1, 1),
    start(1, 1, 1, 0, 0)
  }

  val safe = and {
    s.committedTurns >= 0,
    s.committedTurns <= maxTurns,
    s.committedTurns <= s.turn,
    s.leaseOwner >= 0, s.leaseOwner <= 3,
    s.leaseEpoch >= 0,
    not(s.drainingClobber)
  }

  val converged =
    (s.dirOwner == 1 and s.w1.status == 1 and s.dirInc == s.w1.inc) or
    (s.dirOwner == 2 and s.w2.status == 1 and s.dirInc == s.w2.inc) or
    (s.dirOwner == 3 and s.w3.status == 1 and s.dirInc == s.w3.inc)

  temporal progress = always(eventually(s.committedTurns == maxTurns and converged))

  action directDispatch(wid: int): bool = {
    val target = getW(s, wid)
    val accepted = target.status == 1 and target.inc == s.dirInc and not(target.busy)
    all {
      wid >= 1, wid <= 3,
      s.dirOwner == wid,
      not(s.globalQueued),
      s.leaseOwner == 0,
      s.committedTurns < s.turn,
      if (accepted) {
        val nextEpoch = s.leaseEpoch + 1
        s' = {
          ...s,
          globalQueued: false,
          leaseOwner: wid,
          leaseEpoch: nextEpoch,
          leaseTurn: s.turn,
          pulse: not(s.pulse)
        }
      } else {
        s' = { ...s, globalQueued: true, pulse: not(s.pulse) }
      }
    }
  }

  action globalClaim(wid: int): bool = {
    val w = getW(s, wid)
    val updatedW = { ...w, pendingInc: w.inc }
    val nextSt = setW(s, wid, updatedW)
    all {
      wid >= 1, wid <= 3,
      w.status == 1,
      not(w.busy),
      s.globalQueued,
      s.leaseOwner == 0,
      s.committedTurns < s.turn,
      s' = {
        ...nextSt,
        globalQueued: false,
        leaseOwner: wid,
        leaseEpoch: s.leaseEpoch + 1,
        leaseTurn: s.turn,
        pulse: not(s.pulse)
      }
    }
  }

  action flushAffinityWrite(wid: int, suppressDrain: bool): bool = {
    val w = getW(s, wid)
    val allowed = if (suppressDrain) (w.status == 1 and w.pendingInc == w.inc) else true
    val clobber = (w.status != 1 or w.pendingInc != w.inc) and s.dirOwner != 0 and
      not(s.dirOwner == wid and s.dirInc == w.pendingInc)
    val updatedW = { ...w, pendingInc: 0 }
    val nextSt = setW(s, wid, updatedW)
    all {
      wid >= 1, wid <= 3,
      w.pendingInc > 0,
      allowed,
      s' = {
        ...nextSt,
        dirOwner: wid,
        dirInc: w.pendingInc,
        drainingClobber: s.drainingClobber or clobber,
        pulse: not(s.pulse)
      }
    }
  }

  action commitTurn: bool = {
    val w = getW(s, s.leaseOwner)
    val nextCommitted = s.committedTurns + 1
    val nextTurn = if (s.turn < maxTurns) s.turn + 1 else s.turn
    val nextQueued = nextCommitted < nextTurn and (s.dirOwner == 0 or s.leaseOwner != s.dirOwner)
    all {
      s.leaseOwner != 0,
      s.leaseTurn == s.turn,
      s.committedTurns < s.turn,
      w.status != 0,
      s' = {
        ...s,
        committedTurns: nextCommitted,
        turn: nextTurn,
        leaseOwner: 0,
        leaseTurn: 0,
        globalQueued: s.globalQueued or nextQueued,
        pulse: not(s.pulse)
      }
    }
  }

  action enqueueNextTurnGlobalFallback: bool = all {
    s.committedTurns < s.turn,
    s.leaseOwner == 0,
    not(s.globalQueued),
    s' = { ...s, globalQueued: true, pulse: not(s.pulse) }
  }

  action expireLease: bool = all {
    s.leaseOwner != 0,
    s.churn < maxChurn,
    s' = {
      ...s,
      leaseOwner: 0,
      leaseTurn: 0,
      globalQueued: true,
      churn: s.churn + 1,
      pulse: not(s.pulse)
    }
  }

  action toggleBusy(wid: int, busy: bool): bool = {
    val w = getW(s, wid)
    val nextSt = setW(s, wid, { ...w, busy: busy })
    all {
      wid >= 1, wid <= 3,
      w.status == 1,
      w.busy != busy,
      if (busy) and { s.busyFlips < 1, s.committedTurns < maxTurns, idleActiveCount(s) >= 2 } else true,
      s' = { ...nextSt, busyFlips: if (busy) s.busyFlips + 1 else s.busyFlips, pulse: not(s.pulse) }
    }
  }

  action scaleOut(wid: int): bool = {
    val w = getW(s, wid)
    val nextSt = setW(s, wid, { status: 1, inc: w.inc + 1, busy: false, pendingInc: 0 })
    all {
      wid >= 1, wid <= 3,
      s.committedTurns < maxTurns - 1,
      s.churn < maxChurn,
      w.status == 0,
      s' = { ...nextSt, churn: s.churn + 1, pulse: not(s.pulse) }
    }
  }

  action beginDrain(wid: int, clearPending: bool): bool = {
    val w = getW(s, wid)
    val nextPending = if (clearPending) 0 else w.pendingInc
    val nextSt = setW(s, wid, { ...w, status: 2, busy: false, pendingInc: nextPending })
    val minIdle = if (w.busy) 1 else 2
    all {
      wid >= 1, wid <= 3,
      s.committedTurns < maxTurns - 1,
      s.churn < maxChurn,
      idleActiveCount(s) >= minIdle,
      w.status == 1,
      s' = { ...nextSt, churn: s.churn + 1, pulse: not(s.pulse) }
    }
  }

  action finishStop(wid: int): bool = {
    val w = getW(s, wid)
    val nextSt = setW(s, wid, { ...w, status: 0, busy: false, pendingInc: 0 })
    val loseLease = s.leaseOwner == wid
    val isAbruptKill = w.status == 1
    val minIdle = if (w.busy) 1 else 2
    all {
      wid >= 1, wid <= 3,
      w.status != 0,
      if (isAbruptKill) and {
        s.committedTurns < maxTurns - 1,
        s.churn < maxChurn,
        idleActiveCount(s) >= minIdle
      } else true,
      s' = {
        ...nextSt,
        leaseOwner: if (loseLease) 0 else s.leaseOwner,
        leaseTurn: if (loseLease) 0 else s.leaseTurn,
        globalQueued: s.globalQueued or loseLease,
        churn: if (isAbruptKill) s.churn + 1 else s.churn,
        pulse: not(s.pulse)
      }
    }
  }

  action done: bool = all {
    s.committedTurns == maxTurns,
    converged,
    s.w1.pendingInc == 0,
    s.w2.pendingInc == 0,
    s.w3.pendingInc == 0,
    s.w1.status != 2,
    s.w2.status != 2,
    s.w3.status != 2,
    s' = s
  }

  action step = any {
    { nondet w = Set(1, 2, 3).oneOf(); directDispatch(w) },
    { nondet w = Set(1, 2, 3).oneOf(); globalClaim(w) },
    { nondet w = Set(1, 2, 3).oneOf(); flushAffinityWrite(w, true) },
    commitTurn,
    enqueueNextTurnGlobalFallback,
    expireLease,
    { nondet w = Set(1, 2, 3).oneOf(); nondet b = Set(true, false).oneOf(); toggleBusy(w, b) },
    { nondet w = Set(1, 2, 3).oneOf(); scaleOut(w) },
    { nondet w = Set(1, 2, 3).oneOf(); beginDrain(w, true) },
    { nondet w = Set(1, 2, 3).oneOf(); finishStop(w) },
    done
  }
}
