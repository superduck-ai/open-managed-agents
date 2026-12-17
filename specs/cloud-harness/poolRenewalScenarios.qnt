module poolRenewalScenarios {
  import poolRenewal.* from "./poolRenewal"
  run missingEpochTest = start(2,5,30).then(takeover(true)).then(renewWith(true,false)).expect(not(safe))
  run staleCacheTest = start(2,2,5).then(deferWarm).then(loadWith(false)).expect(not(safe))
  run deadlineTest = start(5,5,29).then(renewWith(true,true)).expect(s.a.epoch == 2 and safe)
  run lateTest = start(2,5,31).then(takeover(false)).then(renewWith(false,true)).expect(s.b.epoch == 2 and safe)
  run collisionTest = start(2,2,14).then(deferWarm).then(renewWith(true,true)).then(renewWith(false,true))
    .then(loadWith(true)).then(renewWith(true,true)).then(renewWith(false,true)).expect(done and safe)
  run earlyTest = start(2,5,0).then(warm).then(tick).then(renewWith(true,true))
    .expect(s.a.due == 7 and not(due(s.b)) and safe)
}
