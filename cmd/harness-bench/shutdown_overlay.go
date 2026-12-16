package main

func shutdownEdits(file string, edits map[string]string) {
	switch file {
	case "affinity.go":
		edits["if ctx.Err() != nil {\n\t\t\tshutdownHeartbeatAndDeregister()"] = "if ctx.Err()!=nil && !probe.WatchFirst(){\n shutdownHeartbeatAndDeregister()"
		edits["_ = watcher.Stop()"] = `probe.Mark("watch_stop_start",-1)
 probe.WatchResult(watcher.Stop())
 probe.Mark("watch_stop_end",-1)`
		edits["_ = kv.Delete(ctx, selfKey)"] = `probe.Mark("kv_delete_start",-1)
 if err:=kv.Delete(ctx,selfKey);err!=nil {probe.Mark("kv_delete_failed",-1)} else {probe.Mark("kv_deleted",-1)}`
	case "serve.go":
		edits["message, err := iter.Next(jetstream.NextContext(shardCtx))"] = `fetchStarted:=time.Now()
 message,err:=iter.Next(jetstream.NextContext(shardCtx))
 if message!=nil {
 received:=time.Now()
 if input,decodeErr:=decodeDelivery(message.Data());decodeErr==nil{
 message=probe.Fetched(message,input.Turn.UUID,fetchStarted,received)
 }
 }`
		edits["defer deliveries.Wait()"] = `defer probe.Mark("deliveries_done",-1)
 defer deliveries.Wait()`
		edits["activeShards[shard] = &shardPoller"] = `probe.Mark("shard_start",shard)
 activeShards[shard] = &shardPoller`
		edits["pollers.Wait()"] = `probe.Mark("pollers_wait",-1)
 pollers.Wait()
 probe.Mark("pollers_done",-1)`
	case "main.go":
		edits["worker.Serve(ctx, wait, timeout)"] = `worker.Serve(ctx, wait, timeout)
 probe.Mark("serve_done",-1)`
		for _, name := range []string{"database", "connection", "redisClient", "tunnelBroker", "sessionEventBus"} {
			anchor := "defer " + name + ".Close()"
			edits[anchor] = `defer probe.Mark("` + name + `_closed",-1)
 ` + anchor + `
 defer probe.Mark("` + name + `_closing",-1)`
		}
	}
}
