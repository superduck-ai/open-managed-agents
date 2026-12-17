module workerSupervisorScenarios {
  import workerSupervisor.* from "./workerSupervisor"
  action pair = register(1,false).then(register(2,false))
  action exitOne = crash(1).then(reap(1))
  action release(i:int): bool = compensate(i,false,false)
  run overwriteTest = init.then(register(1,false)).then(register(2,true)).expect(not(safe))
  run sharedTest = init.then(register(3,false)).then(exitOne).then(compensate(3,true,false)).expect(not(safe))
  run partialTest = init.then(pair).then(exitOne).then(compensate(1,false,true)).then(release(2))
    .expect(s.pending == Set(2)).then(sweep(1)).expect(s.pending == Set(1,2) and safe)
  run startedTest = init.then(pair).then(start(2)).then(exitOne).then(release(1)).then(release(2))
    .expect(s.pending == Set(1) and safe)
  run takeoverTest = init.then(pair).then(crash(1)).then(sweep(2)).then(recover(2)).then(reap(1))
    .then(release(2)).then(release(1)).expect(s.pending == Set(1) and s.done == Set(2) and safe)
  run concurrentTest = init.then(pair).then(register(3,false)).then(crash(1)).then(crash(2))
    .then(reap(2)).then(release(3)).then(reap(1)).then(release(2)).then(release(1)).expect(s.pending == jobs and safe)
  run gracefulTest = init.then(pair).then(start(1)).then(complete(1)).then(exitOne).then(release(2))
    .expect(s.registered == Set(2) and s.pending == Set(2) and safe)
}
