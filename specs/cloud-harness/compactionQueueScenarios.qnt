module compactionQueueScenarios {
  import compactionQueue.* from "./compactionQueue"
  run compact = init.then(toolResult).then(claim)
  run earlyDispatchTest = compact.then(saveWith(false)).expect(not(safe))
  run staleWriteTest = compact.then(expire).then(claim).then(save).then(lateWith(false)).expect(not(safe))
  run continueTest = compact.then(save).then(probe).then(resume).then(claimNext).then(finishNext).expect(done and safe)
  run takeoverTest = init.then(textReply).then(claim).then(expire).then(claim).then(save).then(claimNext).then(late).then(finishNext).expect(done and safe)
  run exhaustedTest = compact.then(failAttempt).then(claim).then(failAttempt).then(claim).then(failAttempt).then(claimNext).then(finishNext).expect(done and safe)
}
