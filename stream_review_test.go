package main

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"testing"
)

const malformedCompletion = "Astra returned a malformed response.completed event."

func TestStreamCompletedWithAnotherStatusReleasesNoTool(t *testing.T) {
	env := newTestEnv(t, sse(itemDone(0, callItem("call_1", "Read", `{}`)),
		`{"type":"response.completed","response":{"id":"r","status":"incomplete","incomplete_details":{"reason":"interrupted"}}}`))
	wantFailure(t, env.post(t, "/v1/messages", plainNoStream), 500, "api_error", malformedCompletion)
}

func TestStreamCompletedWithNullResponseReleasesNoTool(t *testing.T) {
	env := newTestEnv(t, sse(itemDone(0, callItem("call_1", "Read", `{}`)), `{"type":"response.completed","response":null}`))
	wantFailure(t, env.post(t, "/v1/messages", plainNoStream), 500, "api_error", malformedCompletion)
}

func TestStreamCompletedWithUndecodableResponseReleasesNoTool(t *testing.T) {
	env := newTestEnv(t, sse(itemDone(0, callItem("call_1", "Read", `{}`)), `{"type":"response.completed","response":{"status":5}}`))
	wantFailure(t, env.post(t, "/v1/messages", plainNoStream), 500, "api_error", malformedCompletion)
}

func TestStreamEventTypeIsReadWithExactKey(t *testing.T) {
	env := newTestEnv(t, sse(itemDone(0, callItem("call_1", "Read", `{}`)), `{"type":"response.incomplete","Type":"response.completed","response":{"status":"incomplete"}}`))
	wantFailure(t, env.post(t, "/v1/messages", plainNoStream), 400, "invalid_request_error", "Astra returned an unusable response (incomplete).")
}

func TestStreamCompletionStatusIsReadWithExactKey(t *testing.T) {
	env := newTestEnv(t, sse(itemDone(0, callItem("call_1", "Read", `{}`)), `{"type":"response.completed","response":{"status":"incomplete","Status":"completed"}}`))
	wantFailure(t, env.post(t, "/v1/messages", plainNoStream), 500, "api_error", malformedCompletion)
}

func TestStreamItemFoundByIDBindsItsOutputIndex(t *testing.T) {
	_, body := streamOf(t,
		`{"type":"response.output_item.added","item":{"id":"m","type":"message"}}`,
		textDelta(0, "m", "hel"),
		`{"type":"response.output_text.delta","output_index":0,"delta":"lo"}`,
		itemDone(0, backendMessage("m", "hello")),
		completedEvent(""))
	wantEvents(t, body,
		messageStart("msg_TEST2"),
		textStart(0), textDeltaOut(0, "hel"), textDeltaOut(0, "lo"), blockStop(0),
		messageDelta("end_turn", usage300), messageStop)
}

func TestStreamDeltaFoundByItemIDWithoutOutputIndex(t *testing.T) {
	_, body := streamOf(t,
		itemAdded(0, `{"id":"msg_1","type":"message","role":"assistant","content":[]}`),
		`{"type":"response.output_text.delta","item_id":"msg_1","delta":"Hel"}`,
		itemDone(0, backendMessage("msg_1", "Hello")),
		completedEvent(""))
	wantEvents(t, body,
		messageStart("msg_TEST2"),
		textStart(0), textDeltaOut(0, "Hel"), textDeltaOut(0, "lo"), blockStop(0),
		messageDelta("end_turn", usage300), messageStop)
}

func TestStreamDeltasWithoutIdentityShareOneBlock(t *testing.T) {
	_, body := streamOf(t,
		`{"type":"response.output_text.delta","delta":"Hel"}`,
		`{"type":"response.output_text.delta","delta":"lo"}`,
		itemDone(0, backendMessage("msg_1", "Hello")),
		completedEvent(""))
	wantEvents(t, body,
		messageStart("msg_TEST2"),
		textStart(0), textDeltaOut(0, "Hel"), textDeltaOut(0, "lo"), blockStop(0),
		messageDelta("end_turn", usage300), messageStop)
}

func TestStreamMessageStartedWhileReasoningIsOpenWaitsForTheReasoning(t *testing.T) {
	item := reasoningItem("rs_1", "plan")
	env, body := streamOf(t,
		itemAdded(0, `{"id":"rs_1","type":"reasoning","summary":[]}`),
		itemAdded(1, `{"id":"msg_1","type":"message","role":"assistant","content":[]}`),
		textDelta(1, "msg_1", "Hel"),
		itemDone(0, item),
		textDelta(1, "msg_1", "lo"),
		itemDone(1, backendMessage("msg_1", "Hello")),
		completedEvent(""))
	sig := carrierSignature(env.account(), "gpt-6.3-astra", json.RawMessage(item))
	wantEvents(t, body,
		messageStart("msg_TEST2"),
		thinkingStart(0), thinkingDeltaOut(0, "plan"), signatureOut(0, sig), blockStop(0),
		textStart(1), textDeltaOut(1, "Hel"), textDeltaOut(1, "lo"), blockStop(1),
		messageDelta("end_turn", usage300), messageStop)
}

func TestStreamContinuationCarriesTextStreamedWithoutDone(t *testing.T) {
	env := newTestEnv(t, sse(messageAdded, textDelta(0, "msg_1", "visible"), endTurnFalse(usage1000)), okText)
	env.post(t, "/v1/messages", plainNoStream)
	if posts := env.codex.posts(); len(posts) != 2 || !bytes.Contains(posts[1].Body, []byte(string(assistantTextItem("visible", phaseCommentary)))) {
		t.Fatal("streamed text missing from the continuation request")
	}
}

func TestStreamTerminalCodeSurvivesMalformedHeaders(t *testing.T) {
	env := newTestEnv(t, sse(itemDone(0, callItem("call_1", "Read", `{}`)), `{"type":"error","error":{"code":"budget_reached","headers":[]}}`, completedEvent("")))
	wantFailure(t, env.post(t, "/v1/messages", plainNoStream), 400, "invalid_request_error", "ChatGPT quota exhausted (budget_reached).")
}

func TestStreamUnreadableDoneItemIsAnError(t *testing.T) {
	env := newTestEnv(t, sse(itemDone(0, `{"id":"fc_1","type":"function_call","call_id":"c","name":"Read","arguments":5}`), completedEvent("")))
	wantFailure(t, env.post(t, "/v1/messages", plainNoStream), 500, "api_error", "Astra returned an unreadable output item.")
}

func TestStreamRepeatedFunctionCallDoneSendsOneToolUse(t *testing.T) {
	_, body := streamOf(t,
		itemDone(0, callItem("call_1", "Read", `{}`)),
		itemDone(0, callItem("call_1", "Read", `{}`)),
		completedEvent(""))
	if n := strings.Count(body, `"type":"tool_use"`); n != 1 {
		t.Fatalf("%d tool_use blocks", n)
	}
}

func TestStreamRepeatedCallIDSendsOneToolUse(t *testing.T) {
	_, body := streamOf(t,
		itemDone(0, callItem("call_1", "Read", `{}`)),
		itemDone(1, callItem("call_1", "Read", `{}`)),
		completedEvent(""))
	if n := strings.Count(body, `"type":"tool_use"`); n != 1 {
		t.Fatalf("%d tool_use blocks", n)
	}
}

func TestStreamRememberedErrorDecidesACutStream(t *testing.T) {
	env := newTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100000")
		sse(`{"type":"error","error":{"type":"invalid_request_error","code":"validation_error","message":"m"}}`)(w, r)
	})
	wantFailure(t, env.post(t, "/v1/messages", plainRequest), 400, "invalid_request_error", "error event: validation_error")
}

func TestStreamEndTurnFalseWithFunctionCallEndsWithToolUse(t *testing.T) {
	_, body := streamOf(t, itemDone(0, callItem("call_1", "Read", `{}`)), endTurnFalse(usage1000))
	if !strings.Contains(body, `"stop_reason":"tool_use"`) {
		t.Fatal(body)
	}
}

func TestStreamIncompleteWithoutReasonIsUnusable(t *testing.T) {
	env := newTestEnv(t, sse(itemDone(0, callItem("call_1", "Read", `{}`)), `{"type":"response.incomplete","response":{"status":"incomplete"}}`))
	wantFailure(t, env.post(t, "/v1/messages", plainRequest), 400, "invalid_request_error", "Astra returned an unusable response (incomplete).")
}

const removals = `{"type":"response.completed","response":{"status":"completed","input_transformations":[{"type":"reasoning","action":"removed","reason":"prefix_mismatch"},{"type":"reasoning","action":"removed","reason":"prefix_mismatch"},{"type":"reasoning","action":"removed","reason":"secret detail"}]}}`

func removalLog(t *testing.T) string {
	env := newTestEnv(t, sse(itemDone(0, backendMessage("msg_1", "ok")), removals))
	logs := &lockedBuffer{}
	env.gateway.logger = log.New(logs, "", 0)
	env.post(t, "/v1/messages", plainRequest)
	return logs.String()
}

func TestStreamLogsTheCountOfRemovedReasoningItems(t *testing.T) {
	if logs := removalLog(t); !strings.Contains(logs, "astra: backend removed 2 reasoning items (prefix_mismatch)") {
		t.Fatal(logs)
	}
}

func TestStreamLogsAnUnknownRemovalReasonAsOther(t *testing.T) {
	if logs := removalLog(t); !strings.Contains(logs, "astra: backend removed 1 reasoning items (other)") {
		t.Fatal(logs)
	}
}

func TestStreamDeltaWithoutIdentityJoinsTheOpenMessage(t *testing.T) {
	_, body := streamOf(t,
		itemAdded(0, `{"id":"msg_1","type":"message","role":"assistant","content":[]}`),
		`{"type":"response.output_text.delta","delta":"Hel"}`,
		itemDone(0, backendMessage("msg_1", "Hello")),
		completedEvent(""))
	wantEvents(t, body,
		messageStart("msg_TEST2"),
		textStart(0), textDeltaOut(0, "Hel"), textDeltaOut(0, "lo"), blockStop(0),
		messageDelta("end_turn", usage300), messageStop)
}
