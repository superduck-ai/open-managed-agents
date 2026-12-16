module budgetHarnessScenarios {
  import budgetHarness.* from "./budgetHarness"
  run deniedStart = init.then(reach).then(start)
  run raisedFirst = deniedStart.then(raiseLimit)
  run missedRefundTest = raisedFirst.then(parkWith(true, false)).expect(not(safe))
  run strandedTest = raisedFirst.then(parkWith(false, true)).expect(not(safe))
  run retryTest = raisedFirst.then(park).then(claim).then(start).then(commit).expect(done and safe)
  run resumeTest = deniedStart.then(park).then(raiseLimit).then(publish).then(claim).then(stalePark).then(start).then(commit).expect(done and safe)
  run lateCommitTest = init.then(start).then(reach).then(commit).expect(done and safe)
}
