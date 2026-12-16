module recoveryQueueScenarios {
  import recoveryQueue.* from "./recoveryQueue"
  run duplicateTest = init.then(scan(1)).then(scanWith(2,false,false)).expect(not(safe))
  run phantomCountTest = init.then(scan(2)).then(scanWith(1,true,true)).expect(not(safe))
  run leakedReservationTest = init.then(scan(1)).then(cancelWith(false)).expect(not(safe))
  run otherSessionTest = init.then(scan(1)).then(scan(2)).expect(safe and s.other and s.blocked)
  run retryTest = init.then(scan(1)).then(scan(2)).then(cancel).then(nextSweep)
    .then(scan(2)).then(unblock).then(commit).then(scan(1)).then(commit)
    .expect(safe and done and s.reported == 5)
}
