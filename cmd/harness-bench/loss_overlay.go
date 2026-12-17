package main

import "strings"

func lossEdits(file string, edits map[string]string) {
	switch file {
	case "cloud_harness.go":
		anchor := "return h.db.RecordHarnessModelEvents(ctx, lease, codeSession, phase, events, committed)"
		edits[anchor] = strings.Replace(edits[anchor], `probe.Send("model-commit",lease,0)`, `if probe.DropReply("model-commit",lease){
 probe.Send("model-reply-lost",lease,0)
 return nil,context.DeadlineExceeded
 }`, 1)
	case "worker.go":
		ack := "\n\tif err := ackMessage(ctx, message); err != nil {"
		delete(edits, ack)
		edits[ack+"\n\t\treturn err\n\t}"] = `
 if message==nil{probe.DirectEnd(ref,state)}else{
 proofLease:=db.HarnessTurnLease{Ref:ref}
 if state=="completed" && probe.DropReply("F07",proofLease){
 probe.Send("ack-lost",proofLease,0)
 return context.DeadlineExceeded
 }
 if err:=message.DoubleAck(ctx);err!=nil{return err}
 if state=="completed" && probe.DropReply("ack-confirmed",proofLease){
 probe.Send("ack-reply-lost",proofLease,0)
 return context.DeadlineExceeded
 } }`
		settled := `w.logger.InfoContext(ctx, "harness settled delivery acknowledged"`
		edits[settled] = `if message!=nil&&claim.State=="completed"{probe.Send("settled-ack",db.HarnessTurnLease{Ref:ref},0)}
 ` + settled
	}
}
