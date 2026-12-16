module tokenQueue {
  type State = { active: Set[int], waiting: Set[int], done: Set[int],
    canceled: Set[int], persisted: Set[int], refs: int, stalled: bool }
  var s: State
  pure val hot = Set(1,2,3)
  pure val allJobs = Set(1,2,3,4)
  action init = s' = { active: Set(), waiting: allJobs, done: Set(), canceled: Set(),
    persisted: Set(), refs: 3, stalled: true }
  val running = s.active.intersect(hot)
  val live = s.active.union(s.waiting)
  val finished = s.done.union(s.canceled)
  val safe = and {
    s.active.size() <= 2, running.size() <= 1,
    s.waiting.contains(4) implies s.active.size() < 2,
    s.refs == live.intersect(hot).size(), s.persisted == s.done,
    live.intersect(finished) == Set(), s.active.intersect(s.waiting) == Set(),
    live.union(finished) == allJobs, s.done.intersect(s.canceled) == Set()
  }
  val complete = finished == allJobs and s.done.contains(4) and s.refs == 0
  temporal progress = eventually(complete)
  action enterWith(i: int, queue: bool): bool = all {
    s.waiting.contains(i), s.active.size() < 2,
    not(queue) or i == 4 or running == Set(),
    s' = { ...s, waiting: s.waiting.exclude(Set(i)), active: s.active.union(Set(i)) }
  }
  action enter(i: int): bool = enterWith(i,true)
  action cancelWith(i: int, drop: bool): bool = all {
    hot.contains(i), s.waiting.contains(i),
    s' = { ...s, waiting: s.waiting.exclude(Set(i)), canceled: s.canceled.union(Set(i)),
      refs: s.refs - (if (drop) 1 else 0) }
  }
  action cancel(i: int): bool = cancelWith(i,true)
  action release = all { s.stalled, s' = { ...s, stalled: false } }
  action finish(i: int): bool = all {
    s.active.contains(i), i == 4 or not(s.stalled),
    s' = { ...s, active: s.active.exclude(Set(i)), done: s.done.union(Set(i)),
      persisted: s.persisted.union(Set(i)), refs: s.refs - (if (i == 4) 0 else 1) }
  }
  action idleStep = all { complete, s' = s }
  action step = any {
    enter(1),enter(2),enter(3),enter(4),cancel(1),cancel(2),cancel(3),
    release,finish(1),finish(2),finish(3),finish(4),idleStep
  }
}
