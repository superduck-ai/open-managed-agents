module meteringScenarios {
  import metering.* from "./metering"
  run lostCostTest = init.then(settle("premium", 1, 1)).expect(not(safe))
  run overchargeTest = init.then(settle("free", 0, 1)).expect(not(safe))
  run bypassTest = init.then(premium).then(retryWith(false)).expect(not(safe))
  run doubleTest = init.then(premium).then(repeatWith(1)).expect(not(safe))
  run retryTest = init.then(rollback).then(premium).then(retry).then(raiseLimit).then(resume).then(duplicate).then(finish).expect(done and safe)
}
