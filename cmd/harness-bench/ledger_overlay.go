package main

const directPath = "internal/messages/direct.go"
const ledgerPath = "internal/messages/direct_ledger.go"

func ledgerEdits(path string, edits map[string]string) {
	if path == ledgerPath {
		anchor := "return func() {"
		edits[anchor] = `if armErr==nil {
 if a.Price!=nil{probe.Send("ledger-priced",t.scope.Lease,0)}else{probe.Send("ledger-unpriced",t.scope.Lease,0)}
 }
 ` + anchor
		observe := "if err := e.ledger.ObserveHarnessLLM(settleCtx, a, evidence); err != nil {"
		edits[observe] = `if err := e.ledger.ObserveHarnessLLM(settleCtx, a, evidence); err == nil {
 probe.Send("ledger-observed",t.scope.Lease,0)
 } else {`
		return
	}
	edits["type DirectCall struct {"] = `type DirectCall struct {
 benchFinish func()`
	edits["type directObservedBody struct {"] = `type directObservedBody struct {
 benchLease db.HarnessTurnLease`
	edits["return response, nil"] = `body:=response.Body.(*directObservedBody)
 body.benchLease=t.scope.Lease
 t.state.mu.Lock()
 t.state.benchFinish=sync.OnceFunc(func(){
 if probe.DropReply("ledger-facts",body.benchLease){
 probe.Send("ledger-forced",body.benchLease,0)
 if err:=body.Close();err!=nil{probe.Send("ledger-close-error",body.benchLease,0)}
 }
 })
 t.state.mu.Unlock()
 return response,nil`
	facts := "func (c *DirectCall) Facts() (codesessions.HarnessModelFacts, bool) {"
	edits[facts] = facts + `
 if c!=nil{
 c.mu.Lock()
 finish:=c.benchFinish
 c.mu.Unlock()
 if finish!=nil{finish()}
 }`
	closeBody := "func (b *directObservedBody) Close() error {"
	edits[closeBody] = closeBody + `
 probe.Send("ledger-close-called",b.benchLease,0)`
}
