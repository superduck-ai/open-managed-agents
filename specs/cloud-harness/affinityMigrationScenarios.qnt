module affinityMigrationScenarios {
  import affinityMigration.* from "./affinityMigration"

  run scaleOutOverflowMigratesAffinityTest =
    start(1, 1, 0, 1, 1)
      .then(toggleBusy(1, true))
      .then(directDispatch(1))
      .expect(s.globalQueued and s.leaseOwner == 0 and safe)
      .then(scaleOut(3))
      .then(globalClaim(3))
      .then(flushAffinityWrite(3, true))
      .then(commitTurn)
      .expect(s.dirOwner == 3 and s.dirInc == 1 and s.committedTurns == 1 and safe)
      .then(directDispatch(3))
      .expect(s.leaseOwner == 3 and s.leaseEpoch == 2 and safe)

  run gracefulScaleInMigratesCleanlyTest =
    start(1, 1, 1, 0, 0)
      .then(globalClaim(1))
      .then(beginDrain(1, true))
      .then(commitTurn)
      .then(globalClaim(2))
      .then(flushAffinityWrite(2, true))
      .then(commitTurn)
      .expect(s.dirOwner == 2 and s.dirInc == 1 and not(s.drainingClobber) and safe)
      .then(finishStop(1))
      .then(directDispatch(2))
      .expect(s.leaseOwner == 2 and s.committedTurns == 2 and safe)

  run abruptKillScaleInRecoversAndMigratesTest =
    start(1, 1, 0, 1, 1)
      .then(directDispatch(1))
      .expect(s.leaseOwner == 1 and s.leaseEpoch == 1 and safe)
      .then(finishStop(1))
      .expect(s.leaseOwner == 0 and s.globalQueued and safe)
      .then(globalClaim(2))
      .then(flushAffinityWrite(2, true))
      .then(commitTurn)
      .expect(s.dirOwner == 2 and s.leaseEpoch == 2 and s.committedTurns == 1 and safe)
      .then(directDispatch(2))
      .expect(s.leaseOwner == 2 and safe)

  run restartNewIncarnationTriggersNoRespondersTest =
    start(1, 1, 0, 1, 1)
      .then(finishStop(1))
      .then(scaleOut(1))
      .then(directDispatch(1))
      .expect(s.globalQueued and s.leaseOwner == 0 and safe)
      .then(globalClaim(1))
      .then(flushAffinityWrite(1, true))
      .then(commitTurn)
      .expect(s.dirOwner == 1 and s.dirInc == 2 and s.committedTurns == 1 and safe)

  run staleAffinityNeverBreaksOnceCommitTest =
    start(1, 1, 0, 1, 1)
      .then(directDispatch(1))
      .then(expireLease)
      .then(globalClaim(2))
      .then(flushAffinityWrite(2, true))
      .then(commitTurn)
      .expect(s.committedTurns == 1 and s.turn == 2 and s.dirOwner == 2 and safe)

  run drainingWriteMutantClobbersMigrationTest =
    start(1, 1, 0, 0, 0)
      .then(globalClaim(1))
      .then(beginDrain(1, false))
      .then(commitTurn)
      .then(globalClaim(2))
      .then(flushAffinityWrite(2, true))
      .then(flushAffinityWrite(1, false))
      .expect(s.dirOwner == 1 and s.drainingClobber and not(safe))
}
