module approvalExecutionScenarios {
  import approvalExecution.* from "./approvalExecution"
  run accepted = init.then(grant).then(inspect).then(accept)
  run missedSiblingTest = accepted.then(cancelBatch(false)).expect(not(safe))
  run staleDispatchTest = init.then(grant).then(inspect).then(interrupt).then(submit(false)).expect(not(safe))
  run staleChoiceTest = init.then(deny).then(staleChoice(false)).expect(not(safe))
  run lateStartTest = accepted.then(claim).then(interrupt).then(begin).expect(done and safe and s.call == "cancelled")
  run runningTest = accepted.then(claim).then(begin).then(interrupt).then(stop).expect(done and safe)
  run nextTest = init.then(interrupt).then(nextTurn).then(lateChoice).expect(done and safe)
}
