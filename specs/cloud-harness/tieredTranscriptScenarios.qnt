module tieredTranscriptScenarios {
  import tieredTranscript.* from "./tieredTranscript"

  action seedTwoCompacted = init
    .then(appendEntry)
    .then(appendEntry)
    .then(compact)

  run pruneWithoutActiveTest = seedTwoCompacted
    .then(startSeal(false))
    .then(uploadSegment(1, false))
    .then(pruneHotTail(1, false, true))
    .expect(not(safe) and not(noDataLossOnPrune))

  run commitUnverifiedTest = seedTwoCompacted
    .then(startSeal(false))
    .then(uploadSegment(1, true))
    .then(commitManifest(1, false, true))
    .then(pruneHotTail(1, true, true))
    .expect(not(safe) and not(noDataLossOnPrune))

  run orphanGCActiveTest = seedTwoCompacted
    .then(startSeal(false))
    .then(uploadSegment(1, false))
    .then(verifySegment(1))
    .then(commitManifest(1, true, true))
    .then(pruneHotTail(1, true, true))
    .then(orphanGC(1, false))
    .expect(not(safe) and not(noDataLossOnPrune))

  run pruneAboveCompactionTest = init
    .then(appendEntry)
    .then(appendEntry)
    .then(compact)
    .then(appendEntry)
    .then(pruneHotTail(3, false, false))
    .expect(not(safe) and not(coldBoundaryRespected))

  run readWithoutGapRetryTest = seedTwoCompacted
    .then(startRead)
    .then(readManifest)
    .then(startSeal(false))
    .then(uploadSegment(1, false))
    .then(verifySegment(1))
    .then(commitManifest(1, true, true))
    .then(pruneHotTail(1, true, true))
    .then(readHotTail(false))
    .expect(not(safe) and not(noGapInRead))

  run readGapRetryTest = seedTwoCompacted
    .then(startRead)
    .then(readManifest)
    .then(startSeal(false))
    .then(uploadSegment(1, false))
    .then(verifySegment(1))
    .then(commitManifest(1, true, true))
    .then(pruneHotTail(1, true, true))
    .then(readHotTail(true))
    .then(readManifest)
    .then(readHotTail(true))
    .expect(safe and s.lastReadResult == Set(1, 2) and s.lastReadTarget == 2)

  run concurrentAppendAndSealTest = seedTwoCompacted
    .then(startSeal(false))
    .then(uploadSegment(1, false))
    .then(appendEntry)
    .then(verifySegment(1))
    .then(commitManifest(1, true, true))
    .then(pruneHotTail(1, true, true))
    .then(pruneHotTail(2, true, true))
    .then(startRead)
    .then(readManifest)
    .then(readHotTail(true))
    .expect(safe and s.hot == Set(3) and s.lastReadResult == Set(1, 2, 3))

  run racingSealersOrphanGCTest = init
    .then(appendEntry)
    .then(compact)
    .then(startSeal(false))
    .then(uploadSegment(1, false))
    .then(verifySegment(1))
    .then(appendEntry)
    .then(compact)
    .then(startSeal(true))
    .then(uploadSegment(2, false))
    .then(verifySegment(2))
    .then(commitManifest(2, true, true))
    .then(commitManifest(1, true, true))
    .then(orphanGC(1, true))
    .then(pruneHotTail(1, true, true))
    .then(pruneHotTail(2, true, true))
    .expect(safe and s.hot == Set() and activeEnd(s.segs) == 2)

  run corruptedUploadRecoveryTest = seedTwoCompacted
    .then(startSeal(false))
    .then(uploadSegment(1, true))
    .then(verifySegment(1))
    .then(orphanGC(1, true))
    .then(startSeal(false))
    .then(uploadSegment(2, false))
    .then(verifySegment(2))
    .then(commitManifest(2, true, true))
    .then(pruneHotTail(1, true, true))
    .then(pruneHotTail(2, true, true))
    .expect(safe and s.hot == Set() and activeEnd(s.segs) == 2)
}
