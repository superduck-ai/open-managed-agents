module recoverySchedulerScenarios {
  import recoveryScheduler.* from "./recoveryScheduler"
  run fixedTest = init.then(busyWith(false,true,false)).expect(not(safe))
  action busy = busyWith(false,false,false).then(wake)
  action retry = busy.then(busy).then(busy).then(busy).then(busy)
  run spinTest = init.then(busyWith(true,false,true)).then(busyWith(true,false,true)).then(busyWith(true,false,true)).then(busyWith(true,false,true)).expect(not(safe))
  run duplicateTest = init.then(retry)
    .then(release).then(settleWith(true,false)).expect(not(safe))
  run budgetTest = init.then(retry)
    .then(release).then(settleWith(false,true)).expect(not(safe))
  run takeoverTest = init.then(dbError).then(wake).then(retry)
    .then(release).then(settleWith(false,false)).then(deferred).expect(safe and s.wait == 5000)
    .then(repair).then(wake).then(settleWith(false,false)).expect(safe and done)
}
