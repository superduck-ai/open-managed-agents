module shardOutbox {
  type State = { joined: bool, synced: bool, publisher: str, marked: bool, snapshot: bool,
    holder: int, epoch: int, stale: bool, busy: bool, retry: int, hydrated: int,
    calls: int, replies: int, messages: int, replayed: bool }
  var s: State
  action init = s' = { joined: false, synced: false, publisher: "confirmed", marked: false,
    snapshot: false, holder: 0, epoch: 0, stale: false, busy: false, retry: 0,
    hydrated: 0, calls: 0, replies: 0, messages: 1, replayed: false }
  val committed = s.replies == 1
  val done = s.synced and s.publisher == "closed" and not(s.snapshot or s.stale) and
    committed and s.messages == 0
  val safe = and {
    s.replies <= 1, s.replies <= s.calls,
    s.messages == 0 implies committed,
    committed implies (s.holder == 0 and not(s.marked)),
    s.synced implies s.joined,
    s.holder == 2 implies (s.joined and s.hydrated == s.retry),
    s.stale implies s.holder != 1, s.epoch <= 2
  }
  temporal progress = eventually(done)
  action joinWorker = all { not(s.joined), s' = { ...s, joined: true } }
  action refresh = all { s.joined, not(s.synced), s' = { ...s, synced: true } }
  action mark = all {
    s.publisher == "confirmed", s' = { ...s, publisher: "closed", marked: not(committed) }
  }
  action crashPublisher = all {
    s.publisher == "confirmed", s' = { ...s, publisher: "closed", snapshot: s.epoch == 0 }
  }
  action republish = all {
    s.snapshot, s.messages == 1, s' = { ...s, snapshot: false, marked: not(committed) }
  }
  action replay = all {
    s.snapshot, s.messages == 0, s' = { ...s, snapshot: false, messages: 1, replayed: true }
  }
  action claimOld = all {
    not(s.synced), s.epoch == 0,
    s' = { ...s, holder: 1, epoch: 1, calls: 1 }
  }
  action claimNew = all {
    s.joined, s.holder == 0, not(committed),
    s' = { ...s, holder: 2, epoch: s.epoch + 1, calls: s.calls + 1, hydrated: s.retry }
  }
  action conflict = all {
    s.joined, s.holder == 1, not(s.busy), s' = { ...s, busy: true }
  }
  action expire = all {
    s.holder == 1, s' = { ...s, holder: 0, stale: true }
  }
  action deferRetry = all {
    s.holder == 1, not(s.busy), s' = { ...s, holder: 0, retry: 1 }
  }
  action lateWith(fenced: bool): bool = all {
    s.stale, s' = { ...s, stale: false, replies: if (fenced) s.replies else s.replies + 1 }
  }
  action late = lateWith(true)
  action commit = all {
    s.holder != 0, s' = { ...s, holder: 0, replies: s.replies + 1, marked: false, retry: 0 }
  }
  action ackWith(check: bool): bool = all {
    s.messages == 1, committed or not(check), s' = { ...s, messages: 0 }
  }
  action ack = ackWith(true)
  action idleStep = all { done, s' = s }
  action step = any { joinWorker, refresh, mark, crashPublisher, republish, replay,
    claimOld, claimNew, conflict, expire, deferRetry, late, commit, ack, idleStep }
}
