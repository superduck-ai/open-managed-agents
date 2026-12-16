module leaseSweepScenarios {
  import leaseSweep.* from "./leaseSweep"
  action seven = recover.then(recover).then(recover).then(recover).then(recover).then(recover).then(recover)
  action publishEight = send.then(send).then(send).then(send).then(send).then(send).then(send).then(send)
  run orphanTest = start(0).then(recoverWith(false,true)).expect(not(safe))
  run overflowTest = start(0).then(seven).then(recoverWith(true,false)).then(recover).expect(not(safe))
  action stuckPage = noProgressWith(false).then(nextTick).then(recover)
  run persistentFailureTest = start(0).then(seven).then(recover).then(stuckPage)
    .then(stuckPage).then(stuckPage).then(stuckPage).then(stuckPage)
    .expect(not(safe) and s.published == 0 and s.wakes == total)
  run boundaryTest = start(0).then(seven).then(recover).then(publishEight)
    .expect(safe and s.published == 512 and s.expired == 1)
    .then(nextTick).then(recover).then(send).expect(safe and done)
  run lockedTest = start(65).then(seven).then(recover).then(noProgress)
    .then(nextTick).then(rollback).then(publishEight).expect(safe and s.expired == 65)
    .then(nextTick).then(recover).then(recover).then(send).then(send).expect(done and safe)
}
