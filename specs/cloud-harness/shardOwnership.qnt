module shardOwnership {
  pure val workers = Set(1, 2, 3)
  pure val shards = Set(1, 2)
  type State = { version: int, view: int -> int, holder: int -> int,
    old: int -> int, commits: int -> int, expiries: int, stale: bool }
  var s: State
  pure val empty = Map(1 -> 0, 2 -> 0)
  action init = s' = { version: 1, view: Map(1 -> 1, 2 -> 1, 3 -> 1),
    holder: empty, old: empty, commits: empty, expiries: 1, stale: false }

  pure def members(v: int): Set[int] =
    if (v == 1) Set(1, 2) else if (v == 2) Set(2) else if (v == 3) Set(2, 3) else workers
  pure def score(k: int, w: int): int = if (k == w) 3 else if (w == 3) 2 else 1
  def owns(k: int, w: int): bool = members(s.version).contains(w) and
    members(s.view.get(w)).forall(other => score(k, w) >= score(k, other))
  def pullers(k: int): Set[int] = workers.filter(w => owns(k, w))
  val synced = members(s.version).forall(w => s.view.get(w) == s.version)
  val safe = not(s.stale) and shards.forall(k =>
    s.commits.get(k) <= 1 and (synced implies pullers(k).size() == 1))
  val done = synced and s.commits == Map(1 -> 1, 2 -> 1) and s.old == empty
  temporal progress = eventually(done)

  action membership = all {
    s.version < 4,
    s' = { ...s, version: s.version + 1,
      view: if (s.version == 2) s.view.set(3, 3) else if (s.version == 3) s.view.set(1, 4) else s.view }
  }
  action refresh(w: int): bool = all {
    members(s.version).contains(w), s.view.get(w) != s.version,
    s' = { ...s, view: s.view.set(w, s.version) }
  }
  action pull(k: int, w: int): bool = all {
    owns(k, w), s.holder.get(k) == 0, s.commits.get(k) == 0,
    s' = { ...s, holder: s.holder.set(k, w) }
  }
  action expire(k: int): bool = all {
    s.holder.get(k) != 0, s.expiries > 0,
    s' = { ...s, expiries: s.expiries - 1, old: s.old.set(k, s.holder.get(k)), holder: s.holder.set(k, 0) }
  }
  action commit(k: int): bool = all {
    s.holder.get(k) != 0,
    s' = { ...s, holder: s.holder.set(k, 0), commits: s.commits.set(k, s.commits.get(k) + 1) }
  }
  action late(k: int, fenced: bool): bool = all {
    s.old.get(k) != 0,
    s' = { ...s, old: s.old.set(k, 0), stale: s.stale or not(fenced),
      commits: if (fenced) s.commits else s.commits.set(k, s.commits.get(k) + 1) }
  }
  action idleStep = all { done, s' = s }
  action step = {
    nondet k = shards.oneOf()
    nondet w = workers.oneOf()
    any {
      membership, refresh(w), pull(k, w), expire(k), commit(k), late(k, true),
      idleStep
    }
  }
}
