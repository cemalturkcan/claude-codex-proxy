package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestContinuationAndReplayRedactMarkersAlike(t *testing.T) {
	m := mediaPrefix + strings.Repeat("1", 32)
	env := newTestEnv(t, sse(itemDone(0, backendMessage("m", m)), endTurnFalse(usage1000)), okText)
	w := env.post(t, "/v1/messages", plainNoStream)
	var msg Message
	if err := json.Unmarshal(w.Body.Bytes(), &msg); err != nil {
		t.Fatal(err)
	}
	tr, err := translate(t.Context(), Request{Messages: []Message{msg}}, testAccount, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	var sent struct{ Input []json.RawMessage }
	if err := json.Unmarshal(env.codex.posts()[1].Body, &sent); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(sent.Input[1], tr.Input[0]) {
		t.Errorf("continuation item %s differs from replayed item %s", sent.Input[1], tr.Input[0])
	}
}
