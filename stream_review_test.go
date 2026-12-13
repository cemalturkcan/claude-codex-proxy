package main

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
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

func TestStreamUntaggedDeltaBetweenTwoMessagesKeepsBoth(t *testing.T) {
	_, body := streamOf(t,
		itemAdded(0, backendMessage("msg_a", "")),
		`{"type":"response.output_text.delta","delta":"first"}`,
		itemAdded(1, backendMessage("msg_b", "")),
		itemDone(0, backendMessage("msg_a", "first")),
		itemDone(1, backendMessage("msg_b", "second")),
		completedEvent(""))
	wantEvents(t, body,
		messageStart("msg_TEST2"),
		textStart(0), textDeltaOut(0, "first"), blockStop(0),
		textStart(1), textDeltaOut(1, "second"), blockStop(1),
		messageDelta("end_turn", usage300), messageStop)
}

func TestStreamTaggedDeltaIsNotJoinedToAnotherMessage(t *testing.T) {
	_, body := streamOf(t,
		itemAdded(0, backendMessage("msg_a", "")),
		`{"type":"response.output_text.delta","delta":"first"}`,
		textDelta(1, "msg_b", "second"),
		itemDone(0, backendMessage("msg_a", "first")),
		itemDone(1, backendMessage("msg_b", "second")),
		completedEvent(""))
	wantEvents(t, body,
		messageStart("msg_TEST2"),
		textStart(0), textDeltaOut(0, "first"), blockStop(0),
		textStart(1), textDeltaOut(1, "second"), blockStop(1),
		messageDelta("end_turn", usage300), messageStop)
}

const malformedTerminal = "Astra returned a malformed terminal event."

func terminalAfterCall(t *testing.T, events ...string) *httptest.ResponseRecorder {
	t.Helper()
	env := newTestEnv(t, sse(append([]string{itemDone(0, callItem("call_1", "Read", `{}`))}, events...)...))
	return env.post(t, "/v1/messages", plainNoStream)
}

func TestStreamCompletedWithRepeatedStatusIsMalformed(t *testing.T) {
	w := terminalAfterCall(t, `{"type":"response.completed","response":{"status":"incomplete","status":"completed"}}`)
	wantFailure(t, w, 500, "api_error", malformedCompletion)
}

func TestStreamCompletedWithRepeatedResponseIsMalformed(t *testing.T) {
	w := terminalAfterCall(t, `{"type":"response.completed","response":{"status":"incomplete"},"response":{"status":"completed"}}`)
	wantFailure(t, w, 500, "api_error", malformedCompletion)
}

func TestStreamCompletedWithRepeatedIncompleteDetailsIsMalformed(t *testing.T) {
	w := terminalAfterCall(t, `{"type":"response.completed","response":{"status":"completed","incomplete_details":{"reason":"interrupted"},"incomplete_details":null}}`)
	wantFailure(t, w, 500, "api_error", malformedCompletion)
}

func TestStreamCompletedWithRepeatedErrorIsMalformed(t *testing.T) {
	w := terminalAfterCall(t, `{"type":"response.completed","error":{"code":"server_error"},"error":null,"response":{"status":"completed"}}`)
	wantFailure(t, w, 500, "api_error", malformedCompletion)
}

func TestStreamRepeatedTerminalTypeIsMalformed(t *testing.T) {
	w := terminalAfterCall(t, `{"type":"response.incomplete","type":"response.completed","response":{"status":"completed"}}`)
	wantFailure(t, w, 500, "api_error", malformedTerminal)
}

func TestStreamCompletedWithIncompleteDetailsReleasesNoTool(t *testing.T) {
	w := terminalAfterCall(t, `{"type":"response.completed","response":{"incomplete_details":{"reason":"interrupted"}}}`)
	wantFailure(t, w, 500, "api_error", malformedCompletion)
}

func TestStreamCompletedWithResponseErrorReleasesNoTool(t *testing.T) {
	w := terminalAfterCall(t, `{"type":"response.completed","response":{"status":"completed","error":{"code":"server_error"}}}`)
	wantFailure(t, w, 500, "api_error", malformedCompletion)
}

func TestStreamCompletedWithNullDetailsAndErrorReleasesTheTool(t *testing.T) {
	_, body := streamOf(t, itemDone(0, callItem("call_1", "Read", `{}`)),
		`{"type":"response.completed","response":{"id":"r","status":"completed","error":null,"incomplete_details":null,"usage":`+usage1000+`}}`)
	if n := strings.Count(body, `"type":"tool_use"`); n != 1 {
		t.Fatalf("%d tool_use blocks", n)
	}
}

func TestStreamFailedWithMistypedDeltaFieldIsStillAFailure(t *testing.T) {
	w := terminalAfterCall(t, `{"type":"response.failed","delta":{},"response":{"error":{"code":"budget_reached"}}}`, completedEvent(""))
	wantFailure(t, w, 400, "invalid_request_error", "ChatGPT quota exhausted (budget_reached).")
}

func TestStreamIncompleteWithMistypedTextFieldIsStillIncomplete(t *testing.T) {
	w := terminalAfterCall(t, `{"type":"response.incomplete","text":{},"response":{"status":"incomplete"}}`, completedEvent(""))
	wantFailure(t, w, 400, "invalid_request_error", "Astra returned an unusable response (incomplete).")
}

func TestStreamErrorEventWithMistypedDeltaFieldIsStillClassified(t *testing.T) {
	w := terminalAfterCall(t, `{"type":"error","delta":{},"error":{"code":"budget_reached"}}`, completedEvent(""))
	wantFailure(t, w, 400, "invalid_request_error", "ChatGPT quota exhausted (budget_reached).")
}

func TestStreamIncompleteWithUnreadableResponseIsMalformed(t *testing.T) {
	w := terminalAfterCall(t, `{"type":"response.incomplete","response":5}`, completedEvent(""))
	wantFailure(t, w, 500, "api_error", malformedTerminal)
}

func TestStreamFailedWithUnreadableResponseIsMalformed(t *testing.T) {
	w := terminalAfterCall(t, `{"type":"response.failed","response":[]}`, completedEvent(""))
	wantFailure(t, w, 500, "api_error", malformedTerminal)
}

func TestStreamErrorEventWithUnreadableErrorIsMalformed(t *testing.T) {
	w := terminalAfterCall(t, `{"type":"error","error":"budget_reached"}`, completedEvent(""))
	wantFailure(t, w, 500, "api_error", malformedTerminal)
}

func TestStreamFailedWithRepeatedErrorIsMalformed(t *testing.T) {
	w := terminalAfterCall(t, `{"type":"response.failed","response":{"error":{"code":"server_error"},"error":{"code":"budget_reached"}}}`, completedEvent(""))
	wantFailure(t, w, 500, "api_error", malformedTerminal)
}

const unreadableItem = "Astra returned an unreadable output item."

func TestStreamFunctionCallWithNullArgumentsIsUnreadable(t *testing.T) {
	w := terminalAfterCall(t, itemDone(1, `{"id":"fc_2","type":"function_call","call_id":"call_2","name":"Read","arguments":null}`), completedEvent(""))
	wantFailure(t, w, 500, "api_error", unreadableItem)
}

func TestStreamFunctionCallWithoutArgumentsIsUnreadable(t *testing.T) {
	w := terminalAfterCall(t, itemDone(1, `{"id":"fc_2","type":"function_call","call_id":"call_2","name":"Read"}`), completedEvent(""))
	wantFailure(t, w, 500, "api_error", unreadableItem)
}

func TestStreamFunctionCallWithEmptyCallIDIsUnreadable(t *testing.T) {
	w := terminalAfterCall(t, itemDone(1, `{"id":"fc_2","type":"function_call","call_id":"","name":"Read","arguments":"{}"}`), completedEvent(""))
	wantFailure(t, w, 500, "api_error", unreadableItem)
}

func TestStreamFunctionCallWithNullNameIsUnreadable(t *testing.T) {
	w := terminalAfterCall(t, itemDone(1, `{"id":"fc_2","type":"function_call","call_id":"call_2","name":null,"arguments":"{}"}`), completedEvent(""))
	wantFailure(t, w, 500, "api_error", unreadableItem)
}

func TestStreamFunctionCallWithEmptyArgumentsSendsAnEmptyObject(t *testing.T) {
	_, body := streamOf(t, itemDone(0, callItem("call_1", "Read", "")), completedEvent(""))
	if !strings.Contains(body, `"partial_json":"{}"`) {
		t.Fatal(body)
	}
}

func TestStreamHeldMessageIsSentAtCompletion(t *testing.T) {
	_, body := streamOf(t, reasoningAdded, itemDone(1, backendMessage("msg_1", "held")), completedEvent(""))
	if !strings.Contains(body, textDeltaOut(1, "held")[len("content_block_delta "):]) {
		t.Fatal(body)
	}
}

func completedWithOutput(output string) string {
	return `{"type":"response.completed","response":{"id":"resp_1","status":"completed","output":[` + output + `],"usage":` + usage1000 + `}}`
}

func TestStreamReasoningOpenAtCompletionSendsTheMissingSummary(t *testing.T) {
	item := reasoningItem("rs_1", "thought")
	env, body := streamOf(t, reasoningAdded, completedWithOutput(item))
	sig := carrierSignature(env.account(), "gpt-6.3-astra", json.RawMessage(item))
	wantEvents(t, body,
		messageStart("msg_TEST2"),
		thinkingStart(0), thinkingDeltaOut(0, "thought"), signatureOut(0, sig), blockStop(0),
		messageDelta("end_turn", usage300), messageStop)
}

func TestStreamCompletionSendsMissingReasoningSummaryBeforeHeldMessage(t *testing.T) {
	item := reasoningItem("rs_1", "thought")
	env, body := streamOf(t, reasoningAdded, itemDone(1, backendMessage("msg_1", "held")), completedWithOutput(item))
	sig := carrierSignature(env.account(), "gpt-6.3-astra", json.RawMessage(item))
	wantEvents(t, body,
		messageStart("msg_TEST2"),
		thinkingStart(0), thinkingDeltaOut(0, "thought"), signatureOut(0, sig), blockStop(0),
		textStart(1), textDeltaOut(1, "held"), blockStop(1),
		messageDelta("end_turn", usage300), messageStop)
}

func TestStreamReasoningOpenAtCompletionSendsOnlyUnsentSummaryParts(t *testing.T) {
	item := reasoningItem("rs_1", "step one", "step two")
	env, body := streamOf(t, reasoningAdded, summaryDone("rs_1", 0, "step one"), completedWithOutput(item))
	sig := carrierSignature(env.account(), "gpt-6.3-astra", json.RawMessage(item))
	wantEvents(t, body,
		messageStart("msg_TEST2"),
		thinkingStart(0), thinkingDeltaOut(0, "step one"), thinkingDeltaOut(0, "\n\nstep two"), signatureOut(0, sig), blockStop(0),
		messageDelta("end_turn", usage300), messageStop)
}

func TestStreamReasoningOpenAtCompletionIsSignedWithItsCompletedItem(t *testing.T) {
	item := reasoningItem("rs_1", "thought")
	env, body := streamOf(t, reasoningAdded, summaryDone("rs_1", 0, "thought"), completedWithOutput(item))
	wantEvents(t, body,
		messageStart("msg_TEST2"),
		thinkingStart(0), thinkingDeltaOut(0, "thought"), signatureOut(0, carrierSignature(env.account(), "gpt-6.3-astra", json.RawMessage(item))), blockStop(0),
		messageDelta("end_turn", usage300), messageStop)
}

func TestStreamReasoningOpenAtCompletionWithoutItsItemClosesAsKeepalive(t *testing.T) {
	_, body := streamOf(t, reasoningAdded, summaryDone("rs_1", 0, "thought"), completedEvent(""))
	wantEvents(t, body,
		messageStart("msg_TEST2"),
		thinkingStart(0), thinkingDeltaOut(0, "thought"), signatureOut(0, keepaliveSignature), blockStop(0),
		messageDelta("end_turn", usage300), messageStop)
}

func TestStreamReasoningOpenAtCompletionIsKeptForTheContinuation(t *testing.T) {
	item := reasoningItem("rs_1", "thought")
	env := newTestEnv(t,
		sse(reasoningAdded, `{"type":"response.completed","response":{"id":"resp_1","status":"completed","end_turn":false,"output":[`+item+`],"usage":`+usage1000+`}}`),
		sse(itemDone(0, backendMessage("msg_1", "done")), completedEvent("")))
	env.post(t, "/v1/messages", plainRequest)
	if input := string(env.codex.posts()[1].Body); !strings.Contains(input, `"encrypted_content":"enc-rs_1"`) {
		t.Fatal(input)
	}
}

func TestStreamMessageItemWithoutTextEmitsNoTextBlock(t *testing.T) {
	_, body := streamOf(t, itemDone(0, `{"id":"msg_0","type":"message","role":"assistant","content":[]}`), completedEvent(""))
	wantEvents(t, body, messageStart("msg_TEST2"), messageDelta("end_turn", usage300), messageStop)
}

func TestStreamRepeatedMessageDoneSendsOneTextBlock(t *testing.T) {
	_, body := streamOf(t, itemDone(0, backendMessage("msg_1", "hello")), itemDone(0, backendMessage("msg_1", "hello")), completedEvent(""))
	wantEvents(t, body,
		messageStart("msg_TEST2"),
		textStart(0), textDeltaOut(0, "hello"), blockStop(0),
		messageDelta("end_turn", usage300), messageStop)
}

func TestStreamRepeatedMessageAddedOpensOneTextBlock(t *testing.T) {
	_, body := streamOf(t, messageAdded, messageAdded, textDelta(0, "msg_1", "hello"), itemDone(0, backendMessage("msg_1", "hello")), completedEvent(""))
	wantEvents(t, body,
		messageStart("msg_TEST2"),
		textStart(0), textDeltaOut(0, "hello"), blockStop(0),
		messageDelta("end_turn", usage300), messageStop)
}

func TestStreamCallIDRepeatedByAnotherItemSendsOneToolUse(t *testing.T) {
	_, body := streamOf(t,
		itemDone(0, callItem("call_1", "Read", `{}`)),
		itemDone(1, `{"id":"fc_other","type":"function_call","status":"completed","arguments":"{}","call_id":"call_1","name":"Read"}`),
		completedEvent(""))
	if n := strings.Count(body, `"type":"tool_use"`); n != 1 {
		t.Fatalf("%d tool_use blocks:\n%s", n, body)
	}
}

func TestStreamEmptyAddedMessageStaysOutOfTheContinuation(t *testing.T) {
	env := newTestEnv(t,
		sse(messageAdded, itemDone(0, `{"id":"msg_1","type":"message","role":"assistant","content":[]}`), endTurnFalse(usage1000)),
		okText)
	env.post(t, "/v1/messages", plainRequest)
	if input := string(env.codex.posts()[1].Body); strings.Contains(input, `"role":"assistant"`) {
		t.Fatal(input)
	}
}

func TestStreamUsageLimitInAFailedResponseIsNotTheAccountLimit(t *testing.T) {
	env := newTestEnv(t, sse(`{"type":"response.failed","response":{"error":{"code":"usage_limit_reached"}}}`))
	if got := env.post(t, "/v1/messages", plainNoStream); got.Header().Get("x-astra-limit-reset") != "" {
		t.Fatal(got.Code, got.Body.String())
	}
}
