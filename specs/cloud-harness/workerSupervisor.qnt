module workerSupervisor {
  pure val jobs = Set(1,2,3)
  pure def child(i: int): int = if (i == 3) 2 else 1
  type State = {
    dead: Set[int], waited: Set[int], registered: Set[int],
    running: Set[int], started: Set[int], tried: Set[int],
    pending: Set[int], done: Set[int], unsafe: bool, pulse: bool
  }
  var s: State
  action init = s' = {
    dead: Set(), waited: Set(), registered: Set(), running: jobs,
    started: Set(), tried: Set(), pending: Set(), done: Set(),
    unsafe: false, pulse: false
  }
  def live(i: int): bool = s.running.contains(i) and not(s.dead.contains(child(i)))
  action register(i: int, overwrite: bool): bool = all {
    live(i), not(s.registered.contains(i)), not(s.started.contains(i)),
    val prev = if (overwrite) s.registered.filter(j => child(j) != child(i)) else s.registered
    s' = { ...s, registered: prev.union(Set(i)), unsafe: s.unsafe or prev != s.registered }
  }
  action start(i: int): bool = all {
    live(i), not(s.started.contains(i)),
    s' = { ...s, started: s.started.union(Set(i)) }
  }
  action complete(i: int): bool = all {
    live(i), s.started.contains(i),
    s' = { ...s, running: s.running.exclude(Set(i)), done: s.done.union(Set(i)), registered: s.registered.exclude(Set(i)) }
  }
  action crash(w: int): bool = all {
    not(s.dead.contains(w)), s' = { ...s, dead: s.dead.union(Set(w)) }
  }
  action reap(w: int): bool = all {
    s.dead.contains(w), not(s.waited.contains(w)), s' = { ...s, waited: s.waited.union(Set(w)) }
  }
  action compensate(i: int, shared: bool, failed: bool): bool = all {
    s.registered.contains(i), not(s.tried.contains(i)),
    s.waited.contains(child(i)) or (shared and s.waited.size() > 0),
    val ok = not(failed) and s.running.contains(i) and not(s.started.contains(i))
    s' = { ...s, tried: s.tried.union(Set(i)), unsafe: s.unsafe or (ok and not(s.waited.contains(child(i)))),
      running: if (ok) s.running.exclude(Set(i)) else s.running,
      pending: if (ok) s.pending.union(Set(i)) else s.pending }
  }
  action sweep(i: int): bool = all {
    s.running.contains(i), s.dead.contains(child(i)),
    s' = { ...s, running: s.running.exclude(Set(i)), pending: s.pending.union(Set(i)) }
  }
  action recover(i: int): bool = all {
    s.pending.contains(i), s' = { ...s, pending: s.pending.exclude(Set(i)), done: s.done.union(Set(i)) }
  }
  action step = any {
    { nondet w = Set(1,2).oneOf()
      any { crash(w), reap(w) } },
    { nondet i = jobs.oneOf()
      any { register(i,false), start(i), complete(i), compensate(i,false,true),
        compensate(i,false,false), sweep(i), recover(i) } },
    all { s.done == jobs, s' = { ...s, pulse: not(s.pulse) } }
  }
  val safe = and {
    not(s.unsafe), s.running.union(s.pending).union(s.done) == jobs,
    s.running.size()+s.pending.size()+s.done.size() == 3,
    s.tried.forall(i => s.waited.contains(child(i)))
  }
  temporal progress = eventually(s.done == jobs)
}
