module historyCache {
  type State = {
    count: int, epoch: int, memory: int, disk: int, peer: int,
    owner: int, loaded: int, restarts: int, commits: int, dropped: int, pending: int, polluted: bool
  }
  var s: State
  action init = s' = {
    count: 0, epoch: 0, memory: -1, disk: -1, peer: -1,
    owner: 0, loaded: -1, restarts: 0, commits: 0, dropped: 0, pending: -1, polluted: false
  }
  val version = 4 * s.epoch + s.count
  val done = s.commits == 3
  val safe = and {
    s.count + s.dropped == s.commits,
    s.owner != 0 implies s.loaded == version,
    done implies s.owner == 0
  }
  temporal progress = eventually(done)

  action loadWith(worker: int, checkEpoch: bool, contiguous: bool): bool = all {
    not(done), s.owner == 0,
    val base = if (worker == 2) s.peer else if (s.memory >= 0) s.memory else s.disk
    val stale = base < 0 or (checkEpoch and base < 4 * s.epoch)
    val delta = s.count - (if (base >= 4) base - 4 else base)
    val rebuilt = stale or delta < 0 or (delta > 0 and not(contiguous))
    val snapshot = if (rebuilt) version else if (worker == 1 and s.polluted) -1 else base + delta
    s' = { ...s, owner: worker, loaded: snapshot,
      polluted: s.polluted and (worker == 2 or not(rebuilt)),
      memory: if (worker == 1) snapshot else s.memory,
      peer: if (worker == 2) snapshot else s.peer }
  }
  action commit(warm: bool, flush: bool): bool = all {
    s.owner != 0, not(done),
    val warmed = if (warm) s.loaded + 1 else s.loaded
    s' = { ...s, count: s.count + 1, commits: s.commits + 1, owner: 0, loaded: -1,
      pending: if (s.owner == 1 and not(warm) and s.pending < 0) s.loaded else s.pending,
      memory: if (s.owner == 1) warmed else s.memory,
      disk: if (s.owner == 1 and flush) warmed else s.disk,
      peer: if (s.owner == 2) warmed else s.peer }
  }
  action rewrite = all {
    not(done), s.count > 0, s.owner == 0, s.epoch == 0,
    s' = { ...s, epoch: 1 }
  }
  action discard = all {
    not(done), s.count > 0, s.owner == 0, s.epoch == 0,
    s' = { ...s, epoch: 1, count: s.count - 1, dropped: 1 }
  }
  action finishWarm(checkBase: bool): bool = all {
    not(done), s.pending >= 0,
    val sameLength = s.memory >= 0 and s.memory % 4 == s.pending % 4
    val applyDelta = sameLength and (not(checkBase) or s.memory == s.pending)
    s' = { ...s, pending: -1,
      memory: if (applyDelta) s.memory + 1 else s.memory,
      polluted: s.polluted or (applyDelta and s.memory != s.pending) }
  }
  action restart(keepDisk: bool): bool = all {
    not(done), s.restarts < 2, s.owner != 2,
    s' = { ...s, memory: -1, pending: -1, polluted: false, disk: if (keepDisk) s.disk else -1,
      restarts: s.restarts + 1, owner: 0, loaded: -1 }
  }
  action step = any {
    loadWith(1,true,true), loadWith(2,true,true),
    loadWith(1,true,false), loadWith(2,true,false),
    commit(true,true), commit(true,false), commit(false,true), commit(false,false),
    restart(true), restart(false), rewrite, discard, finishWarm(true), all { done, s' = s }
  }
}
