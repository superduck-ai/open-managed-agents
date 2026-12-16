module sandbox {
  pure val attempts = Set(1, 2, 3)
  pure def generation(a: int): int = if (a == 3) 2 else 1

  type State = {
    attempt: int, phase: str, lease: bool, worker: bool,
    pg: int -> str, requests: Set[int], replies: Set[int],
    remote: Set[int], tagged: Set[int], paused: Set[int], cleanup: Set[int],
    released: Set[int], commits: int, stale: bool, failures: int
  }
  var s: State

  action init = s' = {
    attempt: 1, phase: "queued", lease: false, worker: false,
    pg: Map(1 -> "absent", 2 -> "absent", 3 -> "absent"),
    requests: Set(), replies: Set(), remote: Set(), tagged: Set(),
    paused: Set(), cleanup: Set(), released: Set(), commits: 0, stale: false, failures: 1
  }

  def current(a: int): bool = s.attempt == a and s.phase == "running" and s.lease and s.worker
  val running = attempts.filter(a => s.pg.get(a) == "running")
  val terminal = Set("ready", "failed", "cancelled").contains(s.phase)
  val recoverable = s.remote.forall(a =>
    s.pg.get(a) != "retired" or s.tagged.contains(a) or s.cleanup.contains(a))
  val readyBound = (s.phase == "ready") == s.released.contains(generation(s.attempt))
  val bindable = attempts.forall(a => not(Set("creating", "recorded").contains(s.pg.get(a))) or
    (s.phase == "running" and a == s.attempt))
  val safe = and {
    bindable,
    recoverable, not(s.stale), running.size() <= 1, running.subseteq(s.remote),
    running.intersect(s.cleanup) == Set(), s.commits == s.released.size(), readyBound,
    s.phase == "ready" implies running == Set(s.attempt)
  }
  val done = terminal and s.requests == Set() and s.remote == running and s.cleanup == Set()
  temporal progress = eventually(done)

  action bindRow = all {
    s.phase == "queued", bindable,
    s' = { ...s, phase: "running", lease: true, worker: true,
      pg: s.pg.set(s.attempt, "creating") }
  }
  action sendCreate = all {
    current(s.attempt), s.pg.get(s.attempt) == "creating",
    not(s.requests.contains(s.attempt)), not(s.remote.contains(s.attempt)),
    s' = { ...s, requests: s.requests.union(Set(s.attempt)) }
  }

  action created(a: int, tagged: bool): bool = all {
    s.requests.contains(a),
    s' = { ...s, requests: s.requests.exclude(Set(a)), remote: s.remote.union(Set(a)),
      replies: if (a == s.attempt and not(s.worker)) s.replies else s.replies.union(Set(a)),
      tagged: if (tagged) s.tagged.union(Set(a)) else s.tagged }
  }

  action record(a: int, fenced: bool): bool = {
    val valid = current(a) and s.pg.get(a) == "creating"
    all {
      s.replies.contains(a),
      s' = { ...s, replies: s.replies.exclude(Set(a)),
        pg: if (valid or not(fenced)) s.pg.set(a, "recorded") else s.pg,
        stale: s.stale or (not(valid) and not(fenced)) }
    }
  }

  action crash = all {
    s.phase == "running", s.worker,
    s' = { ...s, worker: false, replies: s.replies.exclude(Set(s.attempt)) }
  }
  action expire = all {
    s.lease, s' = { ...s, lease: false }
  }

  action renewExpired(fenced: bool): bool = all {
    s.phase == "running", s.worker, not(s.lease), not(fenced),
    s' = { ...s, lease: true, stale: true }
  }

  action recoverWith(retire: bool): bool = all {
    s.phase == "running", not(s.lease),
    s' = { ...s, phase: if (s.attempt == 1) "queued" else "failed",
      attempt: if (s.attempt == 1) 2 else s.attempt,
      worker: false, pg: if (retire) s.pg.set(s.attempt, "retired") else s.pg,
      cleanup: if (s.pg.get(s.attempt) == "recorded") s.cleanup.union(Set(s.attempt)) else s.cleanup }
  }

  action recover = recoverWith(true)
  action remove = all {
    s.phase == "running",
    s' = { ...s, phase: "cancelled", lease: false, worker: false, pg: s.pg.set(s.attempt, "retired") }
  }

  action complete(a: int): bool = all {
    current(a), s.pg.get(a) == "recorded",
    s' = { ...s, phase: "ready", lease: false, worker: false, pg: s.pg.set(a, "running"),
      commits: s.commits + 1, released: s.released.union(Set(generation(a))) }
  }

  action nextGeneration = all {
    s.attempt < 3, Set("ready", "failed").contains(s.phase),
    s' = { ...s, attempt: 3, phase: "queued",
      pg: if (s.phase == "ready") s.pg.set(s.attempt, "stopped") else s.pg,
      remote: s.remote.exclude(running), paused: s.paused.exclude(running) }
  }

  action pause(a: int): bool = all {
    s.remote.contains(a), not(s.paused.contains(a)),
    s' = { ...s, paused: s.paused.union(Set(a)) }
  }

  action sweep(a: int): bool = all {
    s.remote.contains(a), s.tagged.contains(a), s.pg.get(a) == "retired", not(s.cleanup.contains(a)),
    s' = { ...s, cleanup: s.cleanup.union(Set(a)) }
  }
  action cleanupFailed(a: int): bool = all {
    s.failures > 0, s.cleanup.contains(a),
    s' = { ...s, cleanup: s.cleanup.exclude(Set(a)), failures: s.failures - 1 }
  }

  action kill(a: int): bool = all {
    s.cleanup.contains(a),
    s' = { ...s, cleanup: s.cleanup.exclude(Set(a)),
      remote: s.remote.exclude(Set(a)), paused: s.paused.exclude(Set(a)) }
  }

  action idleStep = all { done, s' = s }
  action step = {
    nondet a = attempts.oneOf()
    any {
      bindRow, sendCreate, created(a, true), record(a, true), crash, expire, recover, remove,
      complete(a), nextGeneration, pause(a), sweep(a), cleanupFailed(a), kill(a), idleStep
    }
  }
}
