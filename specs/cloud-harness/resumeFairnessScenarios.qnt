module resumeFairnessScenarios {
  import resumeFairness.* from "./resumeFairness"

  action contestedRelease(fromInter: bool): bool =
    resetRepeat.then(releaseResumeWith(fromInter, false, true, true, true, false, false, true))

  action fifoMutantRelease(fromInter: bool): bool =
    resetRepeat.then(releaseResumeWith(fromInter, false, true, true, false, false, true, true))

  action unboundedMutantRelease(fromInter: bool): bool =
    resetRepeat.then(releaseResumeWith(fromInter, false, true, true, false, false, false, false))

  run recoveryBacklogInteractivePriorityTest =
    start(1, 0, 4)
      .then(releaseTurnSlot(false, true, true)).expect(s.grant == 1)
      .then(contestedRelease(false)).expect(s.grant == 2 and s.interactive == 1 and s.recovery == 3 and s.streak == 1 and safe)
      .then(contestedRelease(false)).expect(s.grant == 2 and s.interactive == 2 and s.recovery == 2 and s.streak == 2 and safe)
      .then(contestedRelease(false)).expect(s.grant == 2 and s.interactive == 3 and s.recovery == 1 and s.streak == 3 and safe)
      .then(contestedRelease(true)).expect(s.grant == 3 and s.interactive == 2 and s.recovery == 2 and s.streak == 0 and safe)

  run interactiveFloodPreservesRecoveryFloorTest =
    start(1, 4, 0)
      .then(releaseTurnSlot(false, true, true)).expect(s.grant == 1)
      .then(contestedRelease(true)).expect(s.grant == 2 and s.streak == 1 and safe)
      .then(contestedRelease(true)).expect(s.grant == 2 and s.streak == 2 and safe)
      .then(contestedRelease(true)).expect(s.grant == 3 and s.recovery == 1 and s.streak == 0 and safe)

  run interactiveHotWindowCapsRecoveryAndCooldownExpandsToFullTest =
    startIdleInteractive(1, 3, true)
      .then(resetRepeat.then(releaseResumeWith(false, false, false, true, false, false, false, true)))
      .expect(s.grant == 0 and s.recovery == 2 and s.waitRecovery and s.hot and safe)
      .then(cooldownAndExpandRecovery(true))
      .expect(s.grant == 3 and not(s.hot) and s.recovery == 3 and safe)
      .then(cooldownAndExpandRecovery(false))
      .expect(s.grant == 3 and not(s.hot) and s.recovery == 4 and not(s.waitRecovery) and safe)

  run turnReserveProtectedUnderBothResumeLanesTest =
    start(0, 2, 2)
      .then(admitReservedTurn)
      .expect(s.grant == 1 and s.turns == 1 and resumes == 4 and active == 5 and safe)

  run reservedResumeDoesNotGetDisplacedTwiceByTurnsTest =
    start(1, 0, 4)
      .then(releaseResumeWith(false, true, true, true, false, true, false, true))
      .expect(s.grant == 1 and s.reservedKind == 2 and quotaUsed == 4 and safe)
      .then(releaseTurnSlot(true, true, true))
      .expect(s.grant == 2 and s.reservedKind == 0 and s.interactive == 1 and safe)

  run directDoesNotOvertakeWaitingGlobalResumeTest =
    start(1, 2, 2)
      .then(releaseTurnSlot(false, true, false))
      .then(resetRepeat.then(releaseResumeWith(true, false, true, false, true, false, false, true)))
      .expect(s.grant == 2 and not(s.directOvertake) and safe)

  run directAdmittedWhenGlobalQueuesEmptyTest =
    start(1, 2, 1)
      .then(resetRepeat.then(releaseResumeWith(true, false, false, false, false, true, false, true)))
      .expect(s.grant == 1 and not(s.waitTurn) and s.reservedKind == 2 and safe)
      .then(releaseTurnSlot(false, false, false))
      .expect(s.grant == 2 and not(s.waitInteractive) and s.reservedKind == 0 and safe)
      .then(resetRepeat.then(releaseResumeWith(false, false, false, false, false, false, false, true)))
      .expect(s.grant == 3 and not(s.waitRecovery) and safe)
      .then(resetRepeat.then(releaseResumeWith(true, false, false, false, true, false, false, true)))
      .expect(s.grant == 4 and not(s.directOvertake) and safe)

  run fifoMutantStarvesInteractiveBehindRecoveryTest =
    start(1, 0, 4)
      .then(releaseTurnSlot(false, true, true))
      .then(fifoMutantRelease(false)).expect(s.grant == 3 and s.interactive == 0)
      .then(fifoMutantRelease(false)).expect(s.grant == 3 and s.interactive == 0)
      .then(fifoMutantRelease(false)).expect(s.grant == 3 and s.interactive == 0)

  run unboundedMutantStarvesRecoveryTest =
    start(1, 4, 0)
      .then(releaseTurnSlot(false, true, true))
      .then(unboundedMutantRelease(true)).expect(s.grant == 2)
      .then(unboundedMutantRelease(true)).expect(s.grant == 2)
      .then(unboundedMutantRelease(true)).expect(s.grant == 2)
      .then(unboundedMutantRelease(true)).expect(s.grant == 2 and s.recovery == 0 and s.streak > maxStreak)
}
