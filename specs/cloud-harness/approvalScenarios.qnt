module approvalScenarios {
  import approval.* from "./approval"

  run race = init.then(readChoice(1)).then(readChoice(2)).then(decide(2, false, true))
  run doubleDecisionTest = race.then(decide(1, true, false)).expect(not(safe))
  run staleGrantTest = init.then(readChoice(1)).then(interrupt).then(nextTurn)
    .then(decide(1, true, false)).then(promote).expect(not(safe))
  run denialWinsTest = race.then(decide(1, true, true)).expect(safe and s.phase == "closed")
  run nextTurnTest = race.then(nextTurn).then(decide(1, true, true)).expect(s.phase == "pending_approval")
    .then(readChoice(2)).then(decide(2, true, true)).then(promote).then(execute)
    .expect(done and safe and s.executed == Set(2))
  run revokedTest = init.then(readChoice(1)).then(decide(1, true, true)).then(interrupt)
    .expect(safe and s.effects == 0)
}
