module shardOutboxScenarios {
  import shardOutbox.* from "./shardOutbox"
  run overlap = init.then(claimOld).then(joinWorker).then(conflict)
  run earlyAckTest = overlap.then(ackWith(false)).expect(not(safe))
  run staleCommitTest = overlap.then(expire).then(claimNew).then(commit).then(lateWith(false)).expect(not(safe))
  run takeoverTest = overlap.then(refresh).then(expire).then(claimNew).then(late).then(commit).then(mark).then(ack).expect(done and safe)
  run delayedTest = init.then(mark).then(claimOld).then(deferRetry).then(joinWorker).then(refresh).then(claimNew).then(commit).then(ack).expect(done and safe)
  run replayTest = init.then(crashPublisher).then(joinWorker).then(refresh).then(claimNew).then(commit).then(ack).then(replay).then(ack).expect(done and safe)
}
