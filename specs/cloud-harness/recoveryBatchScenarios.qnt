module recoveryBatchScenarios {
  import recoveryBatch.* from "./recoveryBatch"
  run partialTest = init.then(startBatch(4,64)).then(write).then(rollbackWith(true)).expect(not(safe))
  run bypassTest = init.then(startBatch(2,64)).then(arrive).then(write).then(write).then(commit)
    .then(beginWith(8,64,false)).expect(not(safe))
  run retryTest = init.then(startBatch(16,64)).then(write).then(arrive).then(rollback)
    .then(serve).then(startBatch(8,1)).then(write).then(commit)
    .expect(safe and s.pending == 16 and s.charged == 1 and s.tokens == 1000)
}
