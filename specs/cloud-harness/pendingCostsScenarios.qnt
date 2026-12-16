module pendingCostsScenarios {
  import pendingCosts.* from "./pendingCosts"
  run addedTwiceTest = init.then(partial).then(finishWith(false,true)).expect(not(safe))
  run wrongPriceTest = init.then(finishWith(true,false)).expect(not(safe))
  run staleReplayTest = init.then(finish).then(bindA).then(replayWith(false)).expect(not(safe))
  run bypassTest = init.then(finish).then(unpriced).then(price).then(gateWith(false)).expect(not(safe))
  run correctionTest = init.then(partial).then(bindA).then(unpriced).then(abort).then(finish)
    .then(price).then(gate).then(bindB).then(replay).then(bindA).expect(done and safe and paid == 7)
}
