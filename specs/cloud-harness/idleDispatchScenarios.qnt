module idleDispatchScenarios {
  import idleDispatch.* from "./idleDispatch"
  run doubleTest = init.then(commit(true,false)).expect(not(safe))
  run overlapTest = init.then(apiSend).then(commit(false,false)).then(scan(true,false)).expect(not(safe))
  run lostTest = init.then(apiCrash).then(commit(false,true)).then(maintain(1)).then(maintain(2)).then(maintain(3)).expect(s.sent == jobs and safe)
  run failedTest = init.then(commit(false,false)).then(scan(false,true)).then(maintain(1)).then(maintain(2)).expect(s.sent == Set(1,2) and safe)
  run scopeTest = init.then(commit(false,false)).then(scan(false,false)).expect(s.sent == Set(1,2) and safe)
  run markTest = init.then(apiSend).then(commit(false,false)).then(scan(false,false)).then(mark).expect(s.sent == jobs and safe)
}
