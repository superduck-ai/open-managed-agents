module settlementLockScenarios {
  import settlementLock.* from "./settlementLock"
  run lostUpdateTest = init.then(worker).then(commit).then(recovery).then(commitWith(false,true,true)).expect(not(safe))
  run tornWriteTest = init.then(worker).then(commitWith(true,false,true)).expect(not(safe))
  run orphanTest = init.then(worker).then(commitWith(true,true,false)).expect(not(safe))
  run duplicatedTest = init.then(worker).then(commit).then(replayWith(false)).expect(not(safe))
  run staleGateTest = init.then(worker).then(commit).then(recovery).then(commit).then(checkWith(false)).expect(not(safe))
  run interleaveTest = init.then(worker).then(abort).then(recovery).then(commit)
    .then(invalidate).then(worker).then(commit).then(replay).then(rebuild).then(gate).expect(done and safe)
}
