package codesessions

import (
	"encoding/json"
	"testing"
)

func TestIsEphemeralStreamOnlyBatch(t *testing.T) {
	if !isEphemeralStreamOnlyBatch([]preparedWorkerOutputEvent{
		preparedStreamAction{payload: json.RawMessage(`{"type":"event_delta"}`)},
		preparedNoopAction{},
	}) {
		t.Fatal("stream + noop batch must use ephemeral fast path")
	}
	if isEphemeralStreamOnlyBatch([]preparedWorkerOutputEvent{
		preparedStreamAction{payload: json.RawMessage(`{"type":"event_delta"}`)},
		preparedKeepAliveAction{},
	}) {
		t.Fatal("keep_alive must not bypass TouchCodeSessionWorkerActivityForEpoch")
	}
	if isEphemeralStreamOnlyBatch([]preparedWorkerOutputEvent{
		preparedStreamAction{payload: json.RawMessage(`{"type":"event_delta"}`)},
		preparedPublicAction{payloads: []json.RawMessage{json.RawMessage(`{"type":"agent.message"}`)}},
	}) {
		t.Fatal("public output batch must not bypass TouchCodeSessionWorkerActivityForEpoch")
	}
}
