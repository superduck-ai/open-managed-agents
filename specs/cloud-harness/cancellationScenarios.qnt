module cancellationScenarios {
  import cancellation.* from "./cancellation"

  run waiting = init.then(dispatch).then(toolReply)
  run race = waiting.then(resume(true)).then(prepare).then(interrupt).then(signal(false))
  run staleCommitTest = race.then(commit(false)).expect(not(safe))
  run staleWakeTest = waiting.then(interrupt).then(closeSession("deleted")).then(resume(false)).expect(not(safe))
  run lostControlTest = race.then(closeSession("archived")).then(commit(true)).expect(safe and done)
  run lateToolTest = init.then(dispatch).then(interrupt).then(signal(false)).then(toolReply)
    .expect(safe and done and s.tool == "cancelled")
  run commitFirstTest = waiting.then(resume(true)).then(prepare).then(commit(true))
    .then(closeSession("terminated")).expect(safe and done)
}
