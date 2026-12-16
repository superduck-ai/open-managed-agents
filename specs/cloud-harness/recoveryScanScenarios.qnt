module recoveryScanScenarios {
  import recoveryScan.* from "./recoveryScan"
  action legacy = scanWith(2,false,false,false,false)
  action restart = scanWith(1,false,true,true,true)
  run buriedTest = init.then(legacy).then(legacy).then(legacy).expect(not(safe))
  run resetTest = init.then(restart).then(restart).then(restart).expect(not(safe))
  run lockedTest = init.then(scan(2,false)).expect(s.pending == Set(3) and s.locked)
    .then(scan(1,false)).expect(done and safe)
  run rotateTest = init.then(scan(1,true)).then(scan(1,false)).then(scan(1,false)).expect(done and safe)
}
