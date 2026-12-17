module wakeScanScenarios {
  import wakeScan.* from "./wakeScan"
  action old = readWith(false,true)
  action fourOld = old.then(old).then(old).then(old)
  action four = read.then(read).then(read).then(read)
  run blockedPrefixTest = start(8).then(fourOld).then(fourOld).then(old)
    .expect(s.published == Set() and not(done))
  run movingEndTest = start(1).then(read).then(arrive).then(readWith(true,false)).expect(not(safe))
  run ninthPageTest = start(8).then(four).then(four).then(read)
    .expect(safe and done and s.published == Set(9) and s.pending == 1.to(8))
  action nine = four.then(four).then(read)
  run lateRepairTest = start(8).then(read).then(arrive).then(four).then(read).then(read).then(read).then(read)
    .then(read).then(arrive).then(four).then(read).then(read).then(read).then(read)
    .then(nine).expect(done and s.pending == 1.to(8))
    .then(repair).then(four).then(four).expect(safe and done and s.pending == Set())
  run retryTest = start(1).then(read).then(arrive).then(repair).then(four).then(four)
    .expect(s.cursor == 0 and s.pending == Set(1,10)).then(read).then(read).expect(safe and done)
}
