module turnQueueScenarios {
  import turnQueue.* from "./turnQueue"

  run first = init.then(publish(1, 1, true)).then(claim(1))
  run wrongHeadTest = init.then(publish(1, 2, false)).then(claim(1)).expect(not(safe))
  run oldCommitTest = first.then(interrupt(1)).then(finish(1, 1, false)).expect(not(safe))
  run independentTest = first.then(waitTool(1)).then(publish(2, 1, true)).then(claim(2))
    .then(finish(2, 1, true)).expect(lane(1).phase == "waiting" and lane(2).head == 2)
    .then(wake(1)).then(finish(1, 1, true)).expect(safe)
  run rescanTest = first.then(finish(1, 1, true)).then(loseHint(1)).then(rescan(1)).then(publish(1, 2, true))
    .then(claim(1)).expect(lane(1).head == 2 and safe)
  run staleTicketTest = first.then(interrupt(1)).then(publish(1, 2, true)).then(claim(1))
    .then(finish(1, 1, true)).expect(safe and lane(1).head == 2 and lane(1).phase == "running")
}
