module compactionScenarios {
  import compaction.* from "./compaction"

  run retry = init.then(toolResult).then(claim).then(expire).then(claim).then(save(2, true, true))
  run splitPairTest = init.then(takeSnapshot(false)).then(save(1, true, false)).expect(not(safe))
  run staleWriterTest = retry.then(save(1, false, false)).expect(not(safe))
  run prefixRaceTest = init.then(toolResult).then(claim).then(enqueue).then(appendInput(false))
    .then(save(1, true, false)).expect(not(safe))
  run continuationTest = retry.then(save(1, true, false)).then(resume).expect(safe and done)
  run queuedTest = init.then(toolResult).then(claim).then(enqueue).then(save(1, true, false))
    .then(appendInput(true)).expect(safe and done and s.covered == 2)
  run exhaustedTest = init.then(toolResult).then(claim).then(expire).then(claim).then(expire)
    .then(save(2, true, false)).then(save(1, true, false)).expect(done and safe and s.writes == 0)
}
