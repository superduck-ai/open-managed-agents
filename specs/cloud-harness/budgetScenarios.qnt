module budgetScenarios {
  import budget.* from "./budget"

  run capped = init.then(request(1, true)).then(finish(1, true))
  run denied = capped.then(request(2, true))
  run duplicateChargeTest = capped.then(finish(1, false)).expect(not(safe))
  run bypassTest = capped.then(request(2, false)).expect(not(safe))
  run missedTopUpTest = denied.then(raiseLimit).then(park(2, false)).expect(not(safe))
  run raceTest = denied.then(raiseLimit).then(park(2, true)).then(request(2, true))
    .then(finish(2, true)).expect(done and safe)
  run parkedTest = denied.then(park(2, true)).then(raiseLimit).then(wake(2))
    .then(request(2, true)).then(finish(2, true)).then(finish(1, true)).expect(safe and done)
  run inflightTest = init.then(request(1, true)).then(request(2, true))
    .then(finish(1, true)).then(finish(2, true)).expect(safe and done and s.cost > s.limit)
}
