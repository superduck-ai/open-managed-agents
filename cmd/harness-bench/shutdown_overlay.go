package main

func shutdownEdits(file string, edits map[string]string) {
	switch file {
	case "serve.go":
		edits["timer := time.NewTimer(grace)"] = `probe.Mark("grace_start")
 timer := time.NewTimer(grace)`
		edits["expire(codesessions.ErrHarnessDrainTimeout)"] = `probe.Mark("grace_expired")
 expire(codesessions.ErrHarnessDrainTimeout)`
		edits["message, err := iter.Next(jetstream.NextContext(ctx))"] = `fetchStarted:=time.Now()
 message,err:=iter.Next(jetstream.NextContext(ctx))
 if message!=nil {
 received:=time.Now()
 if input,decodeErr:=decodeDelivery(message.Data());decodeErr==nil{
 message=probe.Fetched(message,input.Turn.UUID,fetchStarted,received)
 }
 }`
		edits["defer deliveries.Wait()"] = `defer probe.Mark("deliveries_done")
 defer deliveries.Wait()`
		edits["<-ctx.Done()\n\tif directSub != nil {"] = `if directSub!=nil{probe.DirectReady(w.incarnation)}
 probe.Mark("consumers_started")
 <-ctx.Done()
 probe.Mark("draining")
 if directSub != nil {`
		edits["_ = directSub.Unsubscribe()"] = `if err:=directSub.Unsubscribe();err==nil{probe.Mark("unsubscribed")}`
		edits["pollers.Wait()"] = `probe.Mark("pollers_wait")
 pollers.Wait()
 probe.Mark("pollers_done")`
	case "main.go":
		edits["worker.Serve(ctx, wait, timeout)"] = `worker.Serve(ctx, wait, timeout)
 probe.Mark("serve_done")`
		for _, name := range []string{"database", "connection", "redisClient", "tunnelBroker", "sessionEventBus"} {
			anchor := "defer " + name + ".Close()"
			edits[anchor] = `defer probe.Mark("` + name + `_closed")
 ` + anchor + `
 defer probe.Mark("` + name + `_closing")`
		}
	}
}
