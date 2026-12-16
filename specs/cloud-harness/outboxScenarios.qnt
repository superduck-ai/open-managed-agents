module outboxScenarios {
  import outbox.* from "./outbox"

  run sent = init.then(scan(1)).then(accept(1))
  run confirmed = sent.then(pubAck(1, false))
  run nextWake = confirmed.then(commit(1)).then(ack(1)).then(advance)

  run falseSuccessTest = init.then(scan(1)).then(pubAck(1, true))
    .then(mark(1, true)).expect(not(recoverable))
  run staleMarkTest = nextWake.then(mark(1, false)).expect(not(recoverable))
  run lostPubAckTest = sent.then(crash(1)).then(scan(2)).then(accept(2))
    .then(pubAck(2, false)).then(mark(2, true)).expect(s.queued.get(1) == 1 and safe)
  run crashBeforeMarkTest = confirmed.then(crash(1)).then(scan(2))
    .then(commit(1)).then(ack(1)).then(accept(2)).then(pubAck(2, false))
    .then(mark(2, true)).expect(s.queued == emptyCounts and safe)
  run expiredDedupTest = confirmed.then(crash(1)).then(expire).then(scan(2))
    .then(accept(2)).expect(s.queued.get(1) == 2).then(commit(1))
    .then(ack(1)).then(ack(1)).expect(s.effects.get(1) == 1 and safe)
  run delayedMarkTest = nextWake.then(mark(1, true)).expect(s.pending and safe)
    .then(scan(2)).then(accept(2)).then(pubAck(2, false)).then(mark(2, true))
    .then(commit(2)).then(ack(2)).expect(done and safe)
}
