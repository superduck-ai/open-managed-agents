module commitUnknownScenarios {
  import commitUnknown.* from "./commitUnknown"
  run noRefundTest = init.then(claimLost).then(resolveWith(false,true)).expect(not(safe))
  run reusedEpochTest = init.then(claimRollback).then(claim).then(resolveWith(true,false)).expect(not(safe))
  run takeoverTest = init.then(claimRollback).then(claim).then(resolveClaim).then(start).then(writeLost).then(ack).expect(done and safe)
  run retryTest = init.then(claimLost).then(resolveClaim).then(claim).then(start).then(writeRollback).then(claim).then(start).then(finishRetry).then(ack).expect(done and safe)
}
