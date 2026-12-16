module subagentScenarios {
  import subagent.* from "./subagent"

  run batch = init.then(start(1)).then(start(2)).then(settle(1, "success", true))
  run early = batch.then(settle(2, "failed", true))
  run lostWakeTest = early.then(park(false)).expect(not(safe))
  run cancelledWakeTest = batch.then(cancel).then(settle(2, "success", false)).expect(not(safe))
  run earlyTest = early.then(park(true)).then(resume).expect(done and safe)
  run joinTest = batch.then(park(true)).then(settle(2, "interrupted", true)).then(resume)
    .expect(safe and done and s.consumed == 1)
  run lateTest = batch.then(cancel).then(settle(2, "success", true)).expect(safe and done)
}
