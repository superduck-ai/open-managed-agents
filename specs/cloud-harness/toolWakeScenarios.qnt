module toolWakeScenarios {
  import toolWake.* from "./toolWake"

  run first = init.then(event("A")).then(event("A"))
  run racing = init.then(event("C")).then(event("A")).then(event("A"))

  run legacyInspectTest = first.then(handle("C", true)).expect(not(ackAfterResult))
  run legacySettleTest = racing.then(handle("C", true)).expect(not(ackAfterResult))
  run pendingWakeTest = racing.then(event("C")).expect(s.pending == "wakeB")
    .then(event("C")).expect(s.pending == "wakeB").then(event("A")).then(runB).expect(done and safe)
  run lateInspectionTest = first.then(event("C")).then(event("C")).then(event("A"))
    .then(runB).then(event("C")).expect(done and safe)
  run reverseOrderTest = init.then(event("C")).then(event("C")).then(event("C"))
    .then(event("A")).then(event("A")).then(publish).then(runB).then(event("A"))
    .expect(done and safe)
  run replayTest = first.then(retry("A")).then(event("A"))
    .then(runB).then(event("C")).then(event("C")).then(publish).then(event("C"))
    .then(resumeModel).expect(done and safe and s.published == Set("wakeB", "wakeModel"))
}
