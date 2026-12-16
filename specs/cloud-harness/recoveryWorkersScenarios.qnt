module recoveryWorkersScenarios {
  import recoveryWorkers.* from "./recoveryWorkers"
  run waitingTest = init.then(scan(1)).then(claimWith(1,false,true)).expect(not(safe))
  run staleTest = init.then(scan(1)).then(scan(2)).then(claimWith(1,true,true)).then(finish)
    .then(claimWith(2,true,false)).expect(not(safe))
  run discardTest = init.then(scan(1)).then(scan(2)).then(claimWith(1,true,true))
    .then(probe(2)).then(skipWith(2,true)).expect(not(safe))
  run staleProbeTest = init.then(scan(1)).then(scan(2)).then(claimWith(1,true,true))
    .then(probe(2)).then(abort).then(skipSession(2)).then(settleCold(2))
    .expect(safe and s.pending == Set(1,2)).then(scan(2)).then(claimWith(2,true,true))
    .then(finish).then(settleCold(2)).then(release).then(scan(1))
    .then(claimWith(1,true,true)).then(finish).then(settleCold(1)).expect(done and safe)
  run independentTest = init.then(scan(1)).then(scan(2)).then(claimWith(1,true,true))
    .then(skipSession(2)).then(settleCold(2)).expect(safe and s.paid == Set(3))
    .then(finish).then(settleCold(1)).expect(safe and s.charges == 2)
  run retryTest = init.then(scan(1)).then(scan(2)).then(claimWith(1,true,true)).then(abort)
    .then(claimWith(2,true,true)).then(finish).then(settleCold(2)).expect(safe and s.paid == Set(2,3))
    .then(release).then(scan(1)).then(claimWith(1,true,true)).then(finish).then(settleCold(1)).expect(done and safe)
}
