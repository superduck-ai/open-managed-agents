module shardOwnershipScenarios {
  import shardOwnership.* from "./shardOwnership"

  run takeover = init.then(pull(1, 1)).then(membership).then(expire(1))
    .then(refresh(2)).then(pull(1, 2)).then(commit(1))
  run staleTest = takeover.then(late(1, false)).expect(s.commits.get(1) == 2 and not(safe))
  run gapTest = init.then(membership).expect(pullers(1) == Set())
    .then(refresh(2)).expect(pullers(1) == Set(2) and safe)
  run overlapTest = init.then(membership).then(refresh(2)).then(membership)
    .expect(pullers(1) == Set(2, 3)).then(refresh(2)).expect(pullers(1) == Set(3))
    .then(membership).then(refresh(3)).then(refresh(2)).expect(synced and safe)
  run takeoverTest = takeover.then(late(1, true)).then(pull(2, 2)).then(commit(2)).expect(safe and done)
  run inFlightTest = init.then(pull(1, 1)).then(membership).then(commit(1))
    .expect(s.commits.get(1) == 1 and safe)
}
