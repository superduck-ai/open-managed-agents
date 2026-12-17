module replayWaitScenarios {
  import replayWait.* from "./replayWait"
  run blockedTest = init.then(probeWith(false)).expect(not(safe))
  run staleTest = init.then(resolve(false)).then(enter).then(takeover)
    .then(lockWith(false)).expect(not(safe))
  run doubleChargeTest = init.then(resolve(true)).then(enter).then(lockWith(true))
    .then(settleWith(false)).expect(not(safe))
  run recheckTest = init.then(resolve(false)).then(enter).then(race)
    .then(lockWith(true)).then(resolve(true)).then(settleWith(true)).expect(complete and safe)
  run exhaustedTest = init.then(probe).then(wake).then(probe).then(wake).then(enter)
    .then(lockWith(true)).then(resolve(false)).then(settleWith(true)).expect(complete and safe)
  run canceledTest = init.then(probe).then(cancel).then(resolve(true)).expect(complete and safe)
  run takeoverTest = init.then(probe).then(takeover).then(wake).then(resolve(true)).then(enter)
    .then(lockWith(true)).expect(complete and safe and s.bound == 0)
}
