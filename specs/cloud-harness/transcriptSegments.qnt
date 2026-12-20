module transcriptSegments {
  type Seg = {
    from: int,
    to: int,
    state: str,
    token: int,
    object: str,
    expired: bool
  }

  type Worker = {
    phase: str,
    seg: int,
    token: int
  }

  type Pruner = {
    phase: str,
    from: int,
    to: int
  }

  type Exporter = {
    phase: str,
    sealed: int,
    tail: int,
    segs: Set[int],
    rows: Set[int]
  }

  type State = {
    tail: int,
    compacted: int,
    active: bool,
    turnStart: int,
    turns: int,
    visible: Set[int],
    discarded: Set[int],
    latest: int,
    prunedLatest: int,
    sealed: int,
    pruned: int,
    deleted: bool,
    segs: int -> Seg,
    nextSeg: int,
    nextToken: int,
    workers: int -> Worker,
    pruner: Pruner,
    exporter: Exporter,
    lastExport: Set[int],
    lastExportTail: int,
    exports: int,
    faults: int,
    slowExpiries: int,
    aborts: int,
    orphans: int
  }

  pure val maxSeq = 3
  pure val maxSegs = 4
  pure val maxTurns = 2
  pure val maxFaults = 1
  pure val maxSlowExpiries = 1
  pure val maxExports = 1
  pure val maxAborts = 1
  pure val workerIds = Set(1, 2)

  pure val idleWorker: Worker = { phase: "idle", seg: 0, token: 0 }
  pure val idlePruner: Pruner = { phase: "idle", from: 0, to: 0 }
  pure val idleExporter: Exporter = { phase: "idle", sealed: 0, tail: 0, segs: Set(), rows: Set() }

  var s: State

  pure def seqRange(lo: int, hi: int): Set[int] =
    if (lo <= hi) lo.to(hi) else Set()

  pure def least(a: int, b: int): int =
    if (a <= b) a else b

  pure def greater(a: int, b: int): int =
    if (a >= b) a else b

  pure def maxInSet(xs: Set[int]): int =
    xs.fold(0, (acc, x) => if (x > acc) x else acc)

  def segIds(st: str): Set[int] =
    s.segs.keys().filter(id => s.segs.get(id).state == st)

  pure def segCovers(seg: Seg, seq: int): bool =
    seg.from <= seq and seq <= seg.to

  def coveredByAttached(seq: int): bool =
    segIds("attached").exists(id => segCovers(s.segs.get(id), seq))

  def coveredByIntactAttached(seq: int): bool =
    segIds("attached").exists(id => {
      val seg = s.segs.get(id)
      segCovers(seg, seq) and seg.object == "intact"
    })

  def coveredByIntactSet(ids: Set[int], seq: int): bool =
    ids.exists(id => {
      s.segs.keys().contains(id) and {
        val seg = s.segs.get(id)
        segCovers(seg, seq) and seg.object == "intact"
      }
    })

  def attachedEnd: int =
    maxInSet(segIds("attached").map(id => s.segs.get(id).to))

  def uploading(id: int): bool =
    workerIds.exists(w => {
      val wk = s.workers.get(w)
      wk.seg == id and Set("uploading", "verifying").contains(wk.phase)
    })

  def exporting(id: int): bool =
    s.exporter.phase != "idle" and s.exporter.segs.contains(id)

  def visibleLive: Set[int] =
    s.visible.exclude(s.discarded)

  def attachedDisjoint: bool =
    segIds("attached").forall(a =>
      segIds("attached").forall(b => {
        val sa = s.segs.get(a)
        val sb = s.segs.get(b)
        a == b or sa.to < sb.from or sb.to < sa.from
      })
    )

  def attachedCoversSealed: bool =
    if (s.sealed == 0) {
      segIds("attached") == Set()
    } else {
      segIds("attached").forall(id => {
        val seg = s.segs.get(id)
        seg.from >= 1 and seg.from <= seg.to and seg.to <= s.sealed
      }) and seqRange(1, s.sealed).forall(seq => coveredByAttached(seq)) and attachedDisjoint
    }

  val watermarks = and {
    0 <= s.pruned,
    s.pruned <= s.sealed,
    s.sealed <= s.tail,
    0 <= s.compacted,
    s.compacted <= s.tail,
    s.tail <= maxSeq
  }

  val noDataLoss =
    s.deleted or seqRange(1, s.tail).forall(seq =>
      s.visible.contains(seq) or coveredByIntactAttached(seq)
    )

  val coldBoundary =
    s.deleted or seqRange(s.compacted + 1, s.tail).forall(seq => s.visible.contains(seq))

  val activeRowsKept =
    s.deleted or not(s.active) or seqRange(s.turnStart, s.tail).forall(seq => s.visible.contains(seq))

  val attachedContiguous =
    s.deleted or attachedCoversSealed

  val singlePending =
    segIds("pending").size() <= 1

  val exportComplete =
    s.deleted or s.lastExportTail == 0 or s.lastExport == seqRange(1, s.lastExportTail)

  val latestCorrect =
    s.deleted or s.latest == greater(maxInSet(visibleLive), s.prunedLatest)

  val noOrphanObjects =
    s.orphans == 0 and segIds("deleted").forall(id => s.segs.get(id).object == "none")

  val safe = and {
    watermarks,
    noDataLoss,
    coldBoundary,
    activeRowsKept,
    attachedContiguous,
    singlePending,
    exportComplete,
    latestCorrect,
    noOrphanObjects
  }

  val quiet = and {
    workerIds.forall(w => s.workers.get(w).phase == "idle"),
    s.pruner.phase == "idle",
    s.exporter.phase == "idle",
    segIds("pending") == Set(),
    segIds("abandoned") == Set(),
    segIds("gc_pending") == Set(),
    not(s.deleted) or segIds("attached") == Set()
  }

  val done = and {
    quiet,
    s.deleted or and {
      not(s.active),
      s.tail == maxSeq or s.turns == maxTurns,
      s.sealed == s.tail,
      s.pruned == least(s.sealed, s.compacted)
    }
  }

  temporal progress = eventually(done)

  action init = s' = {
    tail: 0,
    compacted: 0,
    active: false,
    turnStart: 0,
    turns: 0,
    visible: Set(),
    discarded: Set(),
    latest: 0,
    prunedLatest: 0,
    sealed: 0,
    pruned: 0,
    deleted: false,
    segs: Map(),
    nextSeg: 1,
    nextToken: 1,
    workers: workerIds.mapBy(_ => idleWorker),
    pruner: idlePruner,
    exporter: idleExporter,
    lastExport: Set(),
    lastExportTail: 0,
    exports: 0,
    faults: 0,
    slowExpiries: 0,
    aborts: 0,
    orphans: 0
  }

  action startTurn: bool = all {
    not(s.deleted),
    not(s.active),
    s.turns < maxTurns,
    s.tail < maxSeq,
    s' = {
      ...s,
      active: true,
      turnStart: s.tail + 1,
      turns: s.turns + 1
    }
  }

  action appendMessage: bool = all {
    not(s.deleted),
    s.active,
    s.tail < maxSeq,
    val nextSeq = s.tail + 1
    s' = {
      ...s,
      tail: nextSeq,
      visible: s.visible.union(Set(nextSeq)),
      latest: nextSeq
    }
  }

  action compact(cut: int): bool = all {
    not(s.deleted),
    s.compacted < cut,
    cut <= s.tail,
    s' = { ...s, compacted: cut }
  }

  action finishTurn: bool = all {
    not(s.deleted),
    s.active,
    s.tail >= s.turnStart,
    s' = { ...s, active: false, turnStart: 0 }
  }

  action discardTurn(fallback: bool): bool = all {
    not(s.deleted),
    s.active,
    s.tail >= s.turnStart,
    val nextDiscarded = s.discarded.union(seqRange(s.turnStart, s.tail))
    val remaining = s.visible.exclude(nextDiscarded)
    val nextLatest = if (remaining != Set()) {
      maxInSet(remaining)
    } else if (fallback) {
      s.prunedLatest
    } else {
      0
    }
    s' = {
      ...s,
      active: false,
      turnStart: 0,
      discarded: nextDiscarded,
      latest: nextLatest
    }
  }

  action register(w: int): bool = all {
    not(s.deleted),
    s.workers.get(w).phase == "idle",
    segIds("pending") == Set(),
    s.tail > s.sealed,
    s.tail - s.sealed >= 2 or not(s.active),
    s.nextSeg <= maxSegs,
    val seg = {
      from: s.sealed + 1,
      to: s.tail,
      state: "pending",
      token: s.nextToken,
      object: "none",
      expired: false
    }
    s' = {
      ...s,
      segs: s.segs.put(s.nextSeg, seg),
      nextSeg: s.nextSeg + 1,
      nextToken: s.nextToken + 1,
      workers: s.workers.set(w, { phase: "uploading", seg: s.nextSeg, token: s.nextToken })
    }
  }

  action upload(w: int, corrupt: bool): bool = {
    val wk = s.workers.get(w)
    all {
      wk.phase == "uploading",
      s.segs.keys().contains(wk.seg),
      not(corrupt) or s.faults < maxFaults,
      val seg = s.segs.get(wk.seg)
      val nextObj = if (corrupt) "corrupt" else "intact"
      val nextFaults = if (corrupt) s.faults + 1 else s.faults
      if (seg.state == "deleted") {
        s' = {
          ...s,
          segs: s.segs.set(wk.seg, { ...seg, object: nextObj }),
          workers: s.workers.set(w, idleWorker),
          faults: nextFaults,
          orphans: s.orphans + 1
        }
      } else if (seg.state == "pending" and seg.token == wk.token and not(s.deleted)) {
        s' = {
          ...s,
          segs: s.segs.set(wk.seg, { ...seg, object: nextObj }),
          workers: s.workers.set(w, { ...wk, phase: "verifying" }),
          faults: nextFaults
        }
      } else {
        s' = {
          ...s,
          segs: s.segs.set(wk.seg, { ...seg, object: nextObj }),
          workers: s.workers.set(w, idleWorker),
          faults: nextFaults
        }
      }
    }
  }

  action verifyUpload(w: int): bool = {
    val wk = s.workers.get(w)
    all {
      wk.phase == "verifying",
      s.segs.keys().contains(wk.seg),
      val seg = s.segs.get(wk.seg)
      if (s.deleted or seg.state != "pending" or seg.token != wk.token) {
        s' = { ...s, workers: s.workers.set(w, idleWorker) }
      } else if (seg.object == "intact") {
        s' = { ...s, workers: s.workers.set(w, { ...wk, phase: "verified" }) }
      } else {
        s' = {
          ...s,
          segs: s.segs.set(wk.seg, { ...seg, state: "abandoned", token: 0, expired: false }),
          workers: s.workers.set(w, idleWorker)
        }
      }
    }
  }

  action attachWith(w: int, fromPhase: str): bool = {
    val wk = s.workers.get(w)
    all {
      wk.phase == fromPhase,
      s.segs.keys().contains(wk.seg),
      val seg = s.segs.get(wk.seg)
      val ok = not(s.deleted) and seg.state == "pending" and seg.token == wk.token and seg.from == s.sealed + 1
      if (ok) {
        s' = {
          ...s,
          sealed: seg.to,
          segs: s.segs.set(wk.seg, { ...seg, state: "attached", token: 0, expired: false }),
          workers: s.workers.set(w, idleWorker)
        }
      } else {
        s' = { ...s, workers: s.workers.set(w, idleWorker) }
      }
    }
  }

  action attach(w: int): bool = attachWith(w, "verified")

  action attachUnverified(w: int): bool = attachWith(w, "verifying")

  action crash(w: int): bool = {
    val wk = s.workers.get(w)
    all {
      wk.phase != "idle",
      s.faults < maxFaults,
      s' = {
        ...s,
        workers: s.workers.set(w, idleWorker),
        faults: s.faults + 1
      }
    }
  }

  action expire(id: int, slow: bool): bool = all {
    s.segs.keys().contains(id),
    val seg = s.segs.get(id)
    val owned = workerIds.exists(w => {
      val wk = s.workers.get(w)
      wk.phase != "idle" and wk.seg == id and wk.token == seg.token
    })
    all {
      seg.state == "pending",
      not(seg.expired),
      not(uploading(id)),
      if (slow) {
        owned and s.slowExpiries < maxSlowExpiries
      } else {
        not(owned)
      },
      s' = {
        ...s,
        segs: s.segs.set(id, { ...seg, expired: true }),
        slowExpiries: if (slow) s.slowExpiries + 1 else s.slowExpiries
      }
    }
  }

  action takeOver(w: int, id: int): bool = all {
    not(s.deleted),
    s.workers.get(w).phase == "idle",
    s.segs.keys().contains(id),
    val seg = s.segs.get(id)
    all {
      seg.state == "pending",
      seg.expired,
      s' = {
        ...s,
        segs: s.segs.set(id, { ...seg, token: s.nextToken, expired: false }),
        nextToken: s.nextToken + 1,
        workers: s.workers.set(w, { phase: "resuming", seg: id, token: s.nextToken })
      }
    }
  }

  action resume(w: int): bool = {
    val wk = s.workers.get(w)
    all {
      wk.phase == "resuming",
      s.segs.keys().contains(wk.seg),
      val seg = s.segs.get(wk.seg)
      if (s.deleted or seg.state != "pending" or seg.token != wk.token) {
        s' = { ...s, workers: s.workers.set(w, idleWorker) }
      } else if (seg.object == "intact") {
        s' = { ...s, workers: s.workers.set(w, { ...wk, phase: "verified" }) }
      } else {
        s' = {
          ...s,
          segs: s.segs.set(wk.seg, { ...seg, state: "abandoned", token: 0, expired: false }),
          workers: s.workers.set(w, idleWorker)
        }
      }
    }
  }

  action pruneBound(checkIdle: bool, useSealed: bool, useCompacted: bool): bool = all {
    not(s.deleted),
    s.pruner.phase == "idle",
    not(checkIdle) or not(s.active),
    val bound = if (useSealed and useCompacted) {
      least(s.sealed, s.compacted)
    } else if (useSealed) {
      s.sealed
    } else if (useCompacted) {
      s.compacted
    } else {
      s.tail
    }
    all {
      bound > s.pruned,
      s' = { ...s, pruner: { phase: "bounded", from: s.pruned + 1, to: bound } }
    }
  }

  action pruneVerify(checkIdle: bool, useSealed: bool, useCompacted: bool, checkObjects: bool): bool = all {
    s.pruner.phase == "bounded",
    val bound = if (useSealed and useCompacted) {
      least(s.sealed, s.compacted)
    } else if (useSealed) {
      s.sealed
    } else if (useCompacted) {
      s.compacted
    } else {
      s.tail
    }
    val ok = and {
      not(s.deleted),
      not(checkIdle) or not(s.active),
      s.pruner.from == s.pruned + 1,
      s.pruner.to <= bound,
      not(useSealed) or seqRange(s.pruner.from, s.pruner.to).forall(seq =>
        if (checkObjects) coveredByIntactAttached(seq) else coveredByAttached(seq)
      )
    }
    s' = if (ok) {
      { ...s, pruner: { ...s.pruner, phase: "verified" } }
    } else {
      { ...s, pruner: idlePruner }
    }
  }

  action pruneCommit(checkIdle: bool, useSealed: bool, useCompacted: bool): bool = all {
    s.pruner.phase == "verified",
    val bound = if (useSealed and useCompacted) {
      least(s.sealed, s.compacted)
    } else if (useSealed) {
      s.sealed
    } else if (useCompacted) {
      s.compacted
    } else {
      s.tail
    }
    val ok = and {
      not(s.deleted),
      not(checkIdle) or not(s.active),
      s.pruner.from == s.pruned + 1,
      s.pruner.to <= bound,
      not(useSealed) or seqRange(s.pruner.from, s.pruner.to).forall(seq => coveredByAttached(seq))
    }
    if (ok) {
      val prunedRange = seqRange(s.pruner.from, s.pruner.to)
      val deletedLatest = maxInSet(prunedRange.intersect(visibleLive))
      s' = {
        ...s,
        visible: s.visible.exclude(prunedRange),
        pruned: s.pruner.to,
        prunedLatest: greater(s.prunedLatest, deletedLatest),
        pruner: idlePruner
      }
    } else {
      s' = { ...s, pruner: idlePruner }
    }
  }

  action pruneAbort: bool = all {
    s.pruner.phase == "verified",
    s.aborts < maxAborts,
    s' = { ...s, pruner: idlePruner, aborts: s.aborts + 1 }
  }

  action deleteSession: bool = all {
    not(s.deleted),
    val nextSegs = s.segs.keys().fold(s.segs, (m, id) => {
      val seg = m.get(id)
      if (Set("pending", "attached", "abandoned").contains(seg.state)) {
        m.set(id, { ...seg, state: "gc_pending", token: 0, expired: false })
      } else {
        m
      }
    })
    s' = {
      ...s,
      deleted: true,
      active: false,
      turnStart: 0,
      compacted: 0,
      tail: 0,
      sealed: 0,
      pruned: 0,
      latest: 0,
      prunedLatest: 0,
      visible: Set(),
      discarded: Set(),
      lastExport: Set(),
      lastExportTail: 0,
      segs: nextSegs
    }
  }

  action gc(id: int, checkGrace: bool): bool = all {
    s.segs.keys().contains(id),
    val seg = s.segs.get(id)
    all {
      Set("abandoned", "gc_pending").contains(seg.state),
      not(checkGrace) or (not(uploading(id)) and not(exporting(id))),
      s' = {
        ...s,
        segs: s.segs.set(id, { ...seg, state: "deleted", object: "none", expired: false })
      }
    }
  }

  action exportSnapshot(atomic: bool): bool = all {
    not(s.deleted),
    s.exporter.phase == "idle",
    s.exports < maxExports,
    s.tail > 0,
    val snapSegs = segIds("attached").filter(id => s.segs.get(id).to <= s.sealed)
    val snapRows = if (atomic) s.visible.intersect(seqRange(s.sealed + 1, s.tail)) else Set()
    s' = {
      ...s,
      exporter: {
        phase: "snapshotted",
        sealed: s.sealed,
        tail: s.tail,
        segs: snapSegs,
        rows: snapRows
      },
      exports: s.exports + 1
    }
  }

  action exportReadTail: bool = all {
    s.exporter.phase == "snapshotted",
    val fetched = s.visible.intersect(seqRange(s.exporter.sealed + 1, s.exporter.tail))
    val rows = if (s.exporter.rows != Set()) s.exporter.rows else fetched
    s' = {
      ...s,
      exporter: { ...s.exporter, phase: "tail_read", rows: rows }
    }
  }

  action exportFinish: bool = all {
    s.exporter.phase == "tail_read",
    val cold = seqRange(1, s.exporter.sealed).filter(seq => coveredByIntactSet(s.exporter.segs, seq))
    s' = {
      ...s,
      lastExport: cold.union(s.exporter.rows),
      lastExportTail: s.exporter.tail,
      exporter: idleExporter
    }
  }

  action uploadOk(w: int): bool = upload(w, false)

  action uploadCorrupt(w: int): bool = upload(w, true)

  action expireCrashed(id: int): bool = expire(id, false)

  action expireSlow(id: int): bool = expire(id, true)

  action idleStep = all { done, s' = s }

  action step = {
    nondet w = workerIds.oneOf()
    nondet id = 1.to(maxSegs).oneOf()
    nondet cut = 1.to(maxSeq).oneOf()
    any {
      startTurn,
      appendMessage,
      compact(cut),
      finishTurn,
      discardTurn(true),
      register(w),
      uploadOk(w),
      uploadCorrupt(w),
      verifyUpload(w),
      attach(w),
      crash(w),
      expireCrashed(id),
      expireSlow(id),
      takeOver(w, id),
      resume(w),
      pruneBound(true, true, true),
      pruneVerify(true, true, true, true),
      pruneCommit(true, true, true),
      pruneAbort,
      deleteSession,
      gc(id, true),
      exportSnapshot(true),
      exportReadTail,
      exportFinish,
      idleStep
    }
  }
}
