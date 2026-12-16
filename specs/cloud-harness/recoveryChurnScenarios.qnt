module recoveryChurnScenarios {
  import recoveryChurn.* from "./recoveryChurn"
  action restart = sweepWith(ordinary,2,false)
  action replenish = sweepWith(ordinary,1,true)
  run starvationTest = init.then(restart).then(restart).then(restart).expect(not(safe))
  run wrapTest = init.then(replenish).then(replenish).then(replenish).expect(safe and s.paid == Set(3))
    .then(replenish).then(replenish).expect(safe and s.paid == Set(2))
}
