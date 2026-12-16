module tokenQueueScenarios {
  import tokenQueue.* from "./tokenQueue"
  run starvationTest = init.then(enter(1)).then(enterWith(2,false)).expect(not(safe))
  run leakedWaiterTest = init.then(enter(1)).then(cancelWith(2,false)).expect(not(safe))
  run isolatedTest = init.then(enter(1)).then(cancel(2)).then(enter(4)).then(finish(4))
    .expect(safe and s.stalled and s.persisted == Set(4))
  run drainTest = init.then(enter(3)).then(enter(4)).then(finish(4)).then(release)
    .then(finish(3)).then(cancel(1)).then(enter(2)).then(finish(2)).expect(safe and complete)
}
