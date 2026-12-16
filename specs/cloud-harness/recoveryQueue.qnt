module recoveryQueue {
  type State = { scans: Set[int], queued: Set[int], reserved: bool, blocked: bool,
    canceled: bool, other: bool, pending: int, settled: int, reported: int }
  var s: State
  action init = s' = { scans: Set(1,2), queued: Set(), reserved: false, blocked: true,
    canceled: false, other: false, pending: 5, settled: 0, reported: 0 }
  val safe = and {
    s.queued.size() <= 1, s.reserved == (s.queued != Set()),
    s.pending >= 0, s.pending + s.settled == 5, s.reported == s.settled,
    s.scans.intersect(s.queued) == Set()
  }
  val done = s.pending == 0 and s.other and s.scans == Set() and not(s.reserved)
  temporal progress = eventually(done)
  action scanWith(i: int, merge: bool, shareCount: bool): bool = all {
    s.scans.contains(i),
    val skip = s.reserved and merge
    s' = { ...s, scans: s.scans.exclude(Set(i)), reserved: true,
      queued: if (skip) s.queued else s.queued.union(Set(i)),
      other: s.other or skip, reported: s.reported + (if (skip and shareCount) 4 else 0) }
  }
  action scan(i: int): bool = scanWith(i,true,false)
  action cancelWith(drop: bool): bool = all {
    s.reserved, not(s.canceled),
    s' = { ...s, canceled: true, queued: Set(), reserved: not(drop) }
  }
  action cancel = cancelWith(true)
  action unblock = all { s.blocked, s' = { ...s, blocked: false } }
  action commit = all {
    s.reserved, not(s.blocked),
    val count = if (s.pending > 4) 4 else s.pending
    s' = { ...s, queued: Set(), reserved: false, pending: s.pending - count,
      settled: s.settled + count, reported: s.reported + count }
  }
  action nextSweep = all {
    s.scans == Set(), not(s.reserved), s.pending > 0, s' = { ...s, scans: Set(1,2) }
  }
  action finishOther = all {
    not(s.other), not(s.reserved), s.scans == Set(), s' = { ...s, other: true }
  }
  action idleStep = all { done, s' = s }
  action step = any { scan(1), scan(2), cancel, unblock, commit, nextSweep, finishOther, idleStep }
}
