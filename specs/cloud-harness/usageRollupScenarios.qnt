module usageRollupScenarios {
  import usageRollup.* from "./usageRollup"
  run lateTest = init.then(appendEnd).then(beginWith(false)).expect(not(safe))
  run legacyTest = init.then(appendEnd).then(begin).then(rebuildWith(false)).expect(not(safe))
  run replayTest = init.then(appendEnd).then(replayWith(false)).expect(not(safe))
  run recoverTest = init.then(appendEnd).then(begin).then(rebuild).then(replay).then(appendEnd)
    .then(revise).then(removeEnd).then(rebuild).expect(done and safe and s.elapsed == 1 and s.cost == 1)
}
