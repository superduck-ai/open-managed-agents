module deliveryRecoveryScenarios {
  import deliveryRecovery.* from "./deliveryRecovery"
  action retry = fetch.then(admit).then(crash).then(tick).then(tick).then(tick)
  run repeatedInterruptionTest = init.then(retry).then(retry)
    .expect(s.phase == "ready" and s.age == 6 and s.attempts == 2)
    .then(fetch).then(admit).then(finish).expect(s.phase == "done" and safe)
  run starvationCycleTest = init.then(retry).then(retry).then(retry)
    .expect(s == {phase: "ready", remaining: 0, age: 6, attempts: 3, interrupted: false, pulse: false})
    .then(retry)
    .expect(s == {phase: "ready", remaining: 0, age: 6, attempts: 3, interrupted: false, pulse: false})
  run lostBeforeAdmissionTest = init.then(fetch).then(crash).then(tick).then(tick)
    .expect(s.phase == "lost" and s.remaining == 1).then(tick).then(fetch).then(admit).then(finish)
    .expect(s.age == 3 and s.attempts == 2 and safe)
  run drainTimeoutTest = init.then(fetch).then(admit).then(stop).then(expire)
    .then(fetch).then(admit).then(finish).expect(s.age == 0 and s.attempts == 2)
  run gracefulTest = init.then(fetch).then(stop).then(fetch).then(admit).then(stop).then(finish)
    .expect(s.age == 0 and s.phase == "done" and s.attempts == 2 and safe)
}
