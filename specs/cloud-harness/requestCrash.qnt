module requestCrash {
  type State = { phase: str, first: str, epoch: int, starts: int, sends: int, observed: int,
    tokens: int, cents: int, ends: int, rejected: bool, acked: bool, due: int, swept: bool }
  var s: State
  action init = s' = {phase:"ready",first:"none",epoch:1,starts:0,sends:0,observed:0,
    tokens:0,cents:0,ends:0,rejected:false,acked:false,due:0,swept:false}
  val done = s.acked or (s.phase == "abandoned" and s.due == 0)
  val safe = and {
    s.starts >= s.sends, s.starts <= 2, s.epoch >= s.starts,
    s.sends == 0 implies s.first == "none",
    s.first == "partial" implies s.tokens >= 1,
    s.rejected implies (s.epoch == 2 and s.observed >= 3),
    s.sends >= s.ends, s.cents == 2 * s.tokens,
    s.tokens <= s.observed, s.observed <= 3 * s.sends,
    s.ends == 0 implies s.tokens == 0,
    s.ends == 1 implies Set(1,3).contains(s.tokens),
    s.ends == 2 implies Set(4,6).contains(s.tokens),
    Set(0,1).contains(s.due),
    s.due == 0 implies s.tokens == s.observed,
    s.due == 1 implies s.tokens < s.observed,
    s.acked implies (s.tokens == s.observed and s.due == 0),
    s.acked implies (s.phase == "completed" and s.tokens >= 3)
  }
  temporal progress = eventually(done and s.tokens == s.observed)
  val outstanding = s.due == 1 and Set("pending","lost","recovered","abandoned").contains(s.phase)
  action abandon = all {
    s.phase == "lost", s.due == 1, not(s.swept),
    s' = {...s, phase:"abandoned"}
  }
  action improve = all {
    s.phase == "pending", s.first == "partial",
    s' = {...s, first:"settled", observed:3, due:1}
  }
  action sweep = all {
    not(s.swept), not(done),
    Set("lost","received","recovered","completed","pending","abandoned").contains(s.phase),
    s' = if (outstanding) {...s, swept:true, due:0, tokens:s.observed, cents:s.observed*2, ends:1}
         else {...s,swept:true}
  }
  action beforeSend = all {
    s.phase == "ready", s' = {...s, phase:"lost", starts:1}
  }
  action send = all {
    Set("ready","recovered").contains(s.phase), s.cents < 8,
    s' = {...s, phase:"sending",due:0,tokens:s.observed,cents:s.observed*2,ends:if (outstanding) 1 else s.ends, first:if (s.sends == 0) "started" else s.first, starts:s.starts+1, sends:s.sends+1}
  }
  action disconnect = all {
    s.phase == "sending", s.epoch == 1, s' = {...s,phase:"lost",first:"unknown"}
  }
  action loseBuffered = all {
    s.phase == "sending", s.epoch == 1, s' = {...s,phase:"lost"}
  }
  action partial = all {
    s.phase == "sending", s.epoch == 1,
    s' = {...s,phase:"pending",first:"partial",observed:1,tokens:1,cents:2,ends:1}
  }
  action receive = all {
    s.phase == "sending", s' = {...s,phase:"received",due:1,first:if (s.sends == 1) "settled" else s.first,observed:s.observed+3}
  }
  action trailing = all {
    s.phase == "sending", s' = {...s,phase:"received",due:1,first:if (s.sends == 1) "settled" else s.first,observed:s.observed+3}
  }
  action loseUsage = all {
    s.phase == "received", s.epoch == 1, s' = {...s,phase:"lost"}
  }
  action recover = all {
    Set("lost","pending").contains(s.phase), s' = {...s,phase:"recovered",epoch:2}
  }
  action switchWorker = all {
    s.phase == "sending", s.epoch == 1, s' = {...s,phase:"switched",epoch:2}
  }
  action late = all {
    s.phase == "switched", s' = {...s,phase:"recovered",first:"settled",observed:3,due:1,rejected:true}
  }
  action commit = all {
    s.phase == "received",
    s' = {...s,phase:"completed",due:0,ends:s.ends+1,tokens:s.tokens+3,cents:s.cents+6}
  }
  action redeliver = all {
    s.phase == "completed", not(done), s' = {...s,acked:true}
  }
  action idleStep = all { done, s' = s }
  action step = any { beforeSend,send,disconnect,loseBuffered,partial,receive,trailing,loseUsage,
    recover,switchWorker,late,abandon,improve,sweep,commit,redeliver,idleStep }
}
