module ledgerScenarios {
  import ledger.* from "./ledger"
  run rateTest = init.then(change).then(settleWith(false,true,true)).expect(not(safe))
  run deltaTest = init.then(partial).then(settleWith(true,false,true)).expect(not(safe))
  run staleTest = init.then(lose).then(retry).then(settleWith(true,true,false)).expect(not(safe))
  run replayTest = init.then(settle).then(replayWith(false)).expect(not(safe))
  run lateTest = init.then(settle).then(lateWith(false)).expect(not(safe))
  run bypassTest = init.then(partial).then(retryWith(false)).expect(not(safe))
  run retryTest = init.then(lose).then(change).then(retry).then(partial).then(settle).then(replay).then(late).expect(done and safe and s.total == 11)
  run frozenTest = init.then(partial).then(change).then(settle).then(raiseLimit).then(retry).expect(done and safe and s.total == 11)
}
