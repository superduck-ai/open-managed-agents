module subagentWakeScenarios {
  import subagentWake.* from "./subagentWake"
  run waiting = init.then(park).then(settleTool)
  run missingWakeTest = waiting.then(settleChild("rejected", false)).expect(not(safe))
  run doubleClaimTest = waiting.then(report).then(publish).then(resume).then(duplicateWith(false)).expect(not(safe))
  run rejectionTest = waiting.then(reject).then(publish).then(resume).expect(done and safe)
  run inlineTest = init.then(report).then(settleTool).then(latePark).then(resume).expect(s.inline and done and safe)
  run cancelTest = waiting.then(interrupt).then(lateResult).expect(done and safe)
}
