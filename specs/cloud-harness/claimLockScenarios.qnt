module claimLockScenarios {
  import claimLock.* from "./claimLock"
  run staleTest = init.then(retire).then(lockWith(false)).then(grant)
    .then(finish(true, false, false)).expect(not(safe))
  run duplicateTest = init.then(competitor).then(lockWith(false)).then(grant)
    .then(finish(true, false, false)).expect(not(safe))
  run lostTest = init.then(lock).then(grant).then(finish(true, true, true)).expect(not(safe))
  run isolationTest = init.then(wrongTenant).then(lock).expect(s.phase == "done" and s.epoch == 0)
  run retiredTest = init.then(retire).then(lock).expect(s.phase == "done" and s.epoch == 0)
  run canceledTest = init.then(lock).then(cancel).expect(s.immediateRetry and s.epoch == 0)
  run claimedTest = init.then(lock).then(grant).then(finish(true, false, false)).expect(safe and s.epoch == 1)
}
