module queueCancelScenarios {
  import queueCancel.* from "./queueCancel"
  run active = init.then(scan).then(publish).then(claim)
  run takeover = active.then(interrupt).then(rescan).then(claimNext)
  run staleWriteTest = takeover.then(writeFirst(false)).expect(not(safe))
  run resurrectTest = takeover.then(deliverOld(false)).expect(not(safe))
  run cancelWinsTest = takeover.then(commit).then(redeliver).then(finishNext).expect(done and safe and s.replies == 1)
  run commitWinsTest = active.then(commit).then(interrupt).then(redeliver).expect(done and safe and s.second == "interrupted")
  run latePublishTest = init.then(scan).then(interrupt).then(rescan).then(claimNext).then(publish).then(redeliver).then(finishNext).expect(done and safe)
}
