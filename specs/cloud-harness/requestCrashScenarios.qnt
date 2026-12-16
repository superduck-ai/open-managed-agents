module requestCrashScenarios {
  import requestCrash.* from "./requestCrash"
  run missingTest = init.then(send).then(receive).then(loseUsage).then(all {
    s' = {...s,due:0}
  }).expect(not(safe))
  run duplicateTest = init.then(send).then(receive).then(commit).then(all {
    s' = {...s,ends:2,tokens:6,cents:12}
  }).expect(not(safe))
  run abandonedTest = init.then(send).then(receive).then(loseUsage).then(abandon).then(sweep)
    .expect(safe and done and s.ends == 1 and s.cents == 6 and s.sends == 1)
  run advanceTest = init.then(send).then(partial).then(improve).then(sweep)
    .expect(safe and s.tokens == 3 and s.ends == 1 and s.cents == 6)
  run liveTest = init.then(send).then(receive).then(sweep)
    .expect(safe and s.ends == 0 and s.due == 1)
  run orphanTest = init.then(beforeSend).expect(safe and s.sends == 0 and s.cents == 0)
  run lateTest = init.then(send).then(switchWorker).then(late)
    .expect(safe and s.rejected and s.tokens == 0 and s.observed == 3)
  run lostTest = init.then(send).then(receive).then(loseUsage).then(recover)
    .then(send).then(receive).then(commit).then(redeliver)
    .expect(safe and done and s.ends == 2 and s.tokens == 6 and s.observed == 6)
  run partialTest = init.then(send).then(partial).then(recover).then(send)
    .then(trailing).then(commit).then(redeliver).expect(safe and done and s.cents == 8)
}
