module renewalScenarios {
  import renewal.* from "./renewal"
  run reviveTest = init.then(waitWith(false)).expect(not(safe))
  run lateWriteTest = init.then(blocked).then(lateWith(false)).expect(not(safe))
  run overlapTest = init.then(lost).then(probe).then(release).then(takeover).then(start)
    .expect(s.starts == 2 and not(s.oldDone)).then(finish).then(late).expect(done and safe)
  run rollbackTest = init.then(rollback).then(expire).then(stale).then(late).then(takeover).then(start).then(finish).expect(done and safe)
}
