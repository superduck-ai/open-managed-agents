module toolExecutionScenarios {
  import toolExecution.* from "./toolExecution"

  run sent = init.then(accept).then(ack(true)).then(dispatch)
  run unknown = sent.then(begin).then(execute).then(crash)
  run audited = sent.then(begin).then(waitOAuth).then(crash).then(recover(false)).then(lateResult)
  run overwrittenAuditTest = audited.then(conflictWith(false)).expect(not(safe))
  run immutableAuditTest = unknown.then(recover(false)).then(publish).then(consume)
    .then(lateResult).then(conflictAudit).expect(done and safe and s.audit)
  run erasedAuditTest = audited.then(resumeWith(false)).expect(not(safe))
  run lateOAuthTest = audited.then(resumeOAuth).then(publish).then(consume).expect(safe and done)
  run earlyAckTest = init.then(ack(false)).expect(not(safe))
  run blindReplayTest = unknown.then(recover(true)).then(dispatch).then(begin).then(execute).expect(not(safe))
  run lostTest = unknown.then(recover(false)).then(publish).then(consume)
    .expect(done and safe and s.call == "lost")
  run lostReplyTest = sent.then(begin).then(execute).then(receive).then(crash)
    .then(recover(false)).then(publish).then(consume).expect(done and safe and s.call == "lost")
  run beforeStartTest = sent.then(crash).then(recover(false)).then(dispatch).then(begin).then(execute)
    .then(receive).then(persist).then(finalize(true)).then(publish).then(consume).expect(done and safe)
  run repeatEventTest = sent.then(begin).then(execute).then(receive).then(persist).then(finalize(true))
    .then(publish).then(duplicate).then(consume).then(consume).expect(done and safe)
  run cancelledTest = sent.then(begin).then(requestCancel).then(stopped).then(publish)
    .then(consume).expect(done and s.effects == 0)
}
