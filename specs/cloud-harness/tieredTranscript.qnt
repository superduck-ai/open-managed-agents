module tieredTranscript {
  type Segment = {
    startSeq: int,
    endSeq: int,
    state: str,
    verified: bool,
    intact: bool
  }

  type State = {
    tailSeq: int,
    compactedThrough: int,
    hot: Set[int],
    nextSeg: int,
    segs: int -> Segment,
    readerPhase: str,
    readTarget: int,
    readManifestEnd: int,
    readCold: Set[int],
    lastReadTarget: int,
    lastReadResult: Set[int],
    faults: int
  }

  pure val maxSeq = 3
  pure val maxSegs = 4
  pure val maxFaults = 1

  var s: State

  pure def activeIds(segs: int -> Segment): Set[int] =
    segs.keys().filter(id => segs.get(id).state == "active")

  pure def pendingIds(segs: int -> Segment): Set[int] =
    segs.keys().filter(id => Set("pending", "uploaded").contains(segs.get(id).state))

  pure def orphanIds(segs: int -> Segment): Set[int] =
    segs.keys().filter(id => segs.get(id).state == "orphan")

  pure def segCovers(seg: Segment, seq: int): bool =
    seg.startSeq <= seq and seq <= seg.endSeq

  pure def coveredByActive(segs: int -> Segment, seq: int): bool =
    activeIds(segs).exists(id => segCovers(segs.get(id), seq))

  pure def coveredByIntactActive(segs: int -> Segment, seq: int): bool =
    activeIds(segs).exists(id => {
      val seg = segs.get(id)
      segCovers(seg, seq) and seg.intact and seg.verified
    })

  pure def activeEnd(segs: int -> Segment): int =
    activeIds(segs).fold(0, (acc, id) => {
      val e = segs.get(id).endSeq
      if (e > acc) e else acc
    })

  pure def overlapsActive(segs: int -> Segment, startSeq: int, endSeq: int): bool =
    activeIds(segs).exists(id => {
      val seg = segs.get(id)
      not(endSeq < seg.startSeq or startSeq > seg.endSeq)
    })

  pure def activeDisjoint(segs: int -> Segment): bool =
    activeIds(segs).forall(a =>
      activeIds(segs).forall(b => {
        val sa = segs.get(a)
        val sb = segs.get(b)
        a == b or sa.endSeq < sb.startSeq or sb.endSeq < sa.startSeq
      })
    )

  pure def activeWithinCompacted(segs: int -> Segment, compacted: int): bool =
    activeIds(segs).forall(id => {
      val seg = segs.get(id)
      seg.startSeq >= 1 and seg.startSeq <= seg.endSeq and seg.endSeq <= compacted
    })

  pure def seqRange(lo: int, hi: int): Set[int] =
    if (lo <= hi) lo.to(hi) else Set()

  action init = s' = {
    tailSeq: 0,
    compactedThrough: 0,
    hot: Set(),
    nextSeg: 1,
    segs: Map(),
    readerPhase: "idle",
    readTarget: 0,
    readManifestEnd: 0,
    readCold: Set(),
    lastReadTarget: 0,
    lastReadResult: Set(),
    faults: 0
  }

  val noDataLossOnPrune =
    seqRange(1, s.tailSeq).forall(seq =>
      s.hot.contains(seq) or coveredByIntactActive(s.segs, seq)
    )

  val noGapInRead =
    s.lastReadTarget == 0 or s.lastReadResult == seqRange(1, s.lastReadTarget)

  val coldBoundaryRespected =
    seqRange(s.compactedThrough + 1, s.tailSeq).forall(seq => s.hot.contains(seq))

  val safe = and {
    s.compactedThrough <= s.tailSeq,
    noDataLossOnPrune,
    noGapInRead,
    coldBoundaryRespected,
    activeDisjoint(s.segs),
    activeWithinCompacted(s.segs, s.compactedThrough)
  }

  val done = and {
    s.tailSeq == maxSeq,
    s.compactedThrough == maxSeq,
    s.hot == Set(),
    pendingIds(s.segs) == Set(),
    orphanIds(s.segs) == Set(),
    s.readerPhase == "idle",
    s.lastReadTarget == maxSeq
  }

  temporal progress = eventually(done)

  action appendEntry = all {
    s.tailSeq < maxSeq,
    val nextSeq = s.tailSeq + 1
    s' = { ...s, tailSeq: nextSeq, hot: s.hot.union(Set(nextSeq)) }
  }

  action compact = all {
    s.compactedThrough < s.tailSeq,
    s' = { ...s, compactedThrough: s.tailSeq }
  }

  action startSeal(allowRace: bool): bool = {
    val start = activeEnd(s.segs) + 1
    val hasPending = pendingIds(s.segs) != Set()
    all {
      s.compactedThrough >= start,
      s.nextSeg <= maxSegs,
      not(hasPending) or (allowRace and s.faults < maxFaults),
      val seg = {
        startSeq: start,
        endSeq: s.compactedThrough,
        state: "pending",
        verified: false,
        intact: false
      }
      s' = {
        ...s,
        nextSeg: s.nextSeg + 1,
        segs: s.segs.put(s.nextSeg, seg),
        faults: if (hasPending) s.faults + 1 else s.faults
      }
    }
  }

  action uploadSegment(id: int, corrupt: bool): bool = all {
    s.segs.keys().contains(id),
    val seg = s.segs.get(id)
    all {
      seg.state == "pending",
      not(corrupt) or s.faults < maxFaults,
      s' = {
        ...s,
        segs: s.segs.set(id, { ...seg, state: "uploaded", intact: not(corrupt) }),
        faults: if (corrupt) s.faults + 1 else s.faults
      }
    }
  }

  action verifySegment(id: int): bool = all {
    s.segs.keys().contains(id),
    val seg = s.segs.get(id)
    all {
      seg.state == "uploaded",
      not(seg.verified),
      s' = if (seg.intact) {
        ...s,
        segs: s.segs.set(id, { ...seg, verified: true })
      } else {
        ...s,
        segs: s.segs.set(id, { ...seg, state: "orphan" })
      }
    }
  }

  action commitManifest(id: int, checkVerified: bool, checkOverlap: bool): bool = all {
    s.segs.keys().contains(id),
    val seg = s.segs.get(id)
    all {
      seg.state == "uploaded",
      not(checkVerified) or seg.verified,
      val conflicts = checkOverlap and overlapsActive(s.segs, seg.startSeq, seg.endSeq)
      val nextState = if (conflicts) "orphan" else "active"
      s' = {
        ...s,
        segs: s.segs.set(id, { ...seg, state: nextState })
      }
    }
  }

  action pruneHotTail(seq: int, checkActive: bool, checkCompacted: bool): bool = all {
    s.hot.contains(seq),
    not(checkCompacted) or seq <= s.compactedThrough,
    not(checkActive) or coveredByActive(s.segs, seq),
    s' = { ...s, hot: s.hot.exclude(Set(seq)) }
  }

  action orphanGC(id: int, checkOrphan: bool): bool = all {
    s.segs.keys().contains(id),
    val seg = s.segs.get(id)
    all {
      seg.state != "deleted",
      not(checkOrphan) or seg.state == "orphan",
      s' = {
        ...s,
        segs: s.segs.set(id, { ...seg, state: "deleted", intact: false })
      }
    }
  }

  action startRead = all {
    s.readerPhase == "idle",
    s.tailSeq > 0,
    s.lastReadTarget < s.tailSeq,
    s' = {
      ...s,
      readerPhase: "started",
      readTarget: s.tailSeq,
      readManifestEnd: 0,
      readCold: Set()
    }
  }

  action readManifest = all {
    s.readerPhase == "started",
    val covered = activeEnd(s.segs)
    val capped = if (covered > s.readTarget) s.readTarget else covered
    s' = {
      ...s,
      readerPhase: "manifest_read",
      readManifestEnd: capped,
      readCold: seqRange(1, capped)
    }
  }

  action readHotTail(retryOnGap: bool): bool = all {
    s.readerPhase == "manifest_read",
    val expectedHot = seqRange(s.readManifestEnd + 1, s.readTarget)
    val fetchedHot = s.hot.intersect(expectedHot)
    val hasGap = fetchedHot != expectedHot
    s' = if (hasGap and retryOnGap) {
      ...s,
      readerPhase: "started",
      readManifestEnd: 0,
      readCold: Set()
    } else {
      ...s,
      readerPhase: "idle",
      readTarget: 0,
      readManifestEnd: 0,
      readCold: Set(),
      lastReadTarget: s.readTarget,
      lastReadResult: s.readCold.union(fetchedHot)
    }
  }

  action idleStep = all { done, s' = s }

  action step = {
    nondet id = 1.to(maxSegs).oneOf()
    nondet seq = 1.to(maxSeq).oneOf()
    any {
      appendEntry,
      compact,
      startSeal(true),
      uploadSegment(id, false),
      uploadSegment(id, true),
      verifySegment(id),
      commitManifest(id, true, true),
      pruneHotTail(seq, true, true),
      orphanGC(id, true),
      startRead,
      readManifest,
      readHotTail(true),
      idleStep
    }
  }
}
