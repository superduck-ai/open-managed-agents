module recoveryIsolationScenarios {
  import recoveryIsolation.* from "./recoveryIsolation"
  run leakTest = seed(Set(1)).then(stage).then(abortWith(true)).expect(not(safe))
  run dropTest = seed(Set(1)).then(stage).then(commitWith(true, false)).expect(not(safe))
  run overreportTest = seed(Set(1,2)).then(stage).then(commitWith(false, true)).expect(not(safe))
  run bypassTest = seed(Set(1)).then(stage).then(commit).then(checkWith(false)).expect(not(safe))
  run rotationTest = seed(Set(1,2)).then(stage).then(commit)
    .expect(safe and s.charges == 0).then(stage).then(commit)
    .expect(safe and s.paid == Set(3,4)).then(repair).then(stage).then(commit)
    .expect(done == false and safe).then(checkWith(true)).expect(done and safe)
  run retryTest = seed(Set(1)).then(stage).then(abortWith(false)).then(stage).then(commit)
    .then(stage).then(commit).then(checkWith(true))
    .expect(safe and s.pending == Set(1) and s.charges == 3)
    .then(repair).then(stage).then(commit).expect(done and safe)
}
