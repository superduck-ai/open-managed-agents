module resumeQuotaScenarios {
  import resumeQuota.* from "./resumeQuota"
  run smallLimitTest = start(4).then(directResume).then(directResume).then(directResume)
    .then(globalReserve).then(globalStart).expect(safe and not(strictReserve) and active == 4)
  run splitQuotaTest = start(5).then(globalReserve).then(globalStart).then(directResume)
    .then(directResume).then(directResume).then(directWith(false,true)).expect(not(safe))
  run lateAdmissionTest = start(5).then(drain).then(directWith(true,false)).expect(not(safe))
  run saturatedTest = nearCapacity.then(directResume).then(turn)
    .expect(active == 32 and resumes == 25 and safe and capacity(128) == 102)
  run roundingTest = start(6).then(globalReserve).then(globalStart).then(directResume)
    .then(directResume).then(directResume).then(turn).then(turn).expect(safe and s.turns == 2)
  run shutdownTest = start(5).then(globalReserve).then(drain).then(cancelWait).expect(safe and done)
  run singleTest = start(1).then(directResume).then(finishDirect).then(turn).expect(safe)
}
