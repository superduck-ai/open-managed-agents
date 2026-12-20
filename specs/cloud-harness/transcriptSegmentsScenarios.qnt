module transcriptSegmentsScenarios {
  import transcriptSegments.* from "./transcriptSegments"

  action seedOneSealed = init
    .then(startTurn)
    .then(appendMessage)
    .then(finishTurn)
    .then(compact(1))
    .then(register(1))
    .then(upload(1, false))
    .then(verifyUpload(1))
    .then(attach(1))

  action seedOnePruned = seedOneSealed
    .then(pruneBound(true, true, true))
    .then(pruneVerify(true, true, true, true))
    .then(pruneCommit(true, true, true))

  action seedTwoIdle = init
    .then(startTurn)
    .then(appendMessage)
    .then(appendMessage)
    .then(finishTurn)

  run happyPathTest = seedOnePruned
    .then(startTurn)
    .then(appendMessage)
    .then(finishTurn)
    .then(compact(2))
    .then(register(1))
    .then(upload(1, false))
    .then(verifyUpload(1))
    .then(attach(1))
    .then(pruneBound(true, true, true))
    .then(pruneVerify(true, true, true, true))
    .then(pruneCommit(true, true, true))
    .expect(safe and s.sealed == 2 and s.pruned == 2 and s.visible == Set() and s.latest == 2)

  run pruneBeyondCompactedTest = init
    .then(startTurn)
    .then(appendMessage)
    .then(finishTurn)
    .then(register(1))
    .then(upload(1, false))
    .then(verifyUpload(1))
    .then(attach(1))
    .then(pruneBound(true, true, false))
    .then(pruneVerify(true, true, false, true))
    .then(pruneCommit(true, true, false))
    .expect(not(safe) and not(coldBoundary))

  run pruneBeyondSealedTest = seedTwoIdle
    .then(compact(2))
    .then(pruneBound(true, false, true))
    .then(pruneVerify(true, false, true, false))
    .then(pruneCommit(true, false, true))
    .expect(not(safe) and not(noDataLoss))

  run pruneUnverifiedObjectTest = seedTwoIdle
    .then(compact(2))
    .then(register(1))
    .then(upload(1, true))
    .then(attachUnverified(1))
    .then(pruneBound(true, true, true))
    .then(pruneVerify(true, true, true, false))
    .then(pruneCommit(true, true, true))
    .expect(not(safe) and not(noDataLoss))

  run pruneVerifyBlocksCorruptTest = seedTwoIdle
    .then(compact(2))
    .then(register(1))
    .then(upload(1, true))
    .then(attachUnverified(1))
    .then(pruneBound(true, true, true))
    .then(pruneVerify(true, true, true, true))
    .then(pruneCommit(true, true, true))
    .fail()

  run pruneActiveTurnTest = init
    .then(startTurn)
    .then(appendMessage)
    .then(appendMessage)
    .then(compact(2))
    .then(register(1))
    .then(upload(1, false))
    .then(verifyUpload(1))
    .then(attach(1))
    .then(pruneBound(false, true, true))
    .then(pruneVerify(false, true, true, true))
    .then(pruneCommit(false, true, true))
    .expect(not(safe) and not(activeRowsKept))

  run pruneWaitsForIdleTest = seedOneSealed
    .then(pruneBound(true, true, true))
    .then(startTurn)
    .then(pruneVerify(true, true, true, true))
    .then(pruneCommit(true, true, true))
    .fail()

  run discardWithoutFallbackTest = seedOnePruned
    .then(startTurn)
    .then(appendMessage)
    .then(discardTurn(false))
    .expect(not(safe) and not(latestCorrect))

  run discardWithFallbackTest = seedOnePruned
    .then(startTurn)
    .then(appendMessage)
    .then(discardTurn(true))
    .expect(safe and s.latest == 1 and s.prunedLatest == 1)

  run nonAtomicExportTest = seedTwoIdle
    .then(compact(2))
    .then(exportSnapshot(false))
    .then(register(1))
    .then(upload(1, false))
    .then(verifyUpload(1))
    .then(attach(1))
    .then(pruneBound(true, true, true))
    .then(pruneVerify(true, true, true, true))
    .then(pruneCommit(true, true, true))
    .then(exportReadTail)
    .then(exportFinish)
    .expect(not(safe) and not(exportComplete))

  run atomicExportTest = seedTwoIdle
    .then(compact(2))
    .then(exportSnapshot(true))
    .then(register(1))
    .then(upload(1, false))
    .then(verifyUpload(1))
    .then(attach(1))
    .then(pruneBound(true, true, true))
    .then(pruneVerify(true, true, true, true))
    .then(pruneCommit(true, true, true))
    .then(exportReadTail)
    .then(exportFinish)
    .expect(safe and s.lastExport == Set(1, 2) and s.lastExportTail == 2)

  run gcDuringUploadTest = seedTwoIdle
    .then(register(1))
    .then(deleteSession)
    .then(gc(1, false))
    .then(upload(1, false))
    .expect(not(safe) and not(noOrphanObjects))

  run gcWaitsForUploadTest = seedTwoIdle
    .then(register(1))
    .then(deleteSession)
    .then(gc(1, true))
    .fail()

  run corruptUploadRecoveryTest = seedTwoIdle
    .then(compact(2))
    .then(register(1))
    .then(upload(1, true))
    .then(verifyUpload(1))
    .then(gc(1, true))
    .then(register(2))
    .then(upload(2, false))
    .then(verifyUpload(2))
    .then(attach(2))
    .then(pruneBound(true, true, true))
    .then(pruneVerify(true, true, true, true))
    .then(pruneCommit(true, true, true))
    .expect(safe and s.sealed == 2 and s.pruned == 2 and s.segs.get(1).state == "deleted")

  run staleAttachRejectedTest = seedTwoIdle
    .then(register(1))
    .then(upload(1, false))
    .then(verifyUpload(1))
    .then(expire(1, true))
    .then(takeOver(2, 1))
    .then(attach(1))
    .expect(safe and s.segs.get(1).state == "pending" and s.segs.get(1).token == 2 and s.sealed == 0 and s.workers.get(1).phase == "idle")

  run sessionDeleteTest = seedTwoIdle
    .then(deleteSession)
    .then(register(1))
    .fail()

  run sessionDeleteGcTest = seedOneSealed
    .then(deleteSession)
    .then(gc(1, true))
    .expect(safe and s.deleted and s.segs.get(1).state == "deleted" and s.segs.get(1).object == "none")
}
