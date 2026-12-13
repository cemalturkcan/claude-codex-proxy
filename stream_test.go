package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func streamOf(t *testing.T, events ...string) (*testGatewayEnv, string) {
	t.Helper()
	env := newTestEnv(t, sse(events...))
	w := env.post(t, "/v1/messages", plainRequest)
	if w.Code != 200 {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	return env, w.Body.String()
}

func wantFailure(t *testing.T, w interface {
	Result() *http.Response
}, status int, kind, message string) {
	t.Helper()
	resp := w.Result()
	var body struct {
		Type  string
		Error struct{ Type, Message string }
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != status || body.Type != "error" || body.Error.Type != kind || body.Error.Message != message {
		t.Fatalf("got %d %+v, want %d %s %q", resp.StatusCode, body, status, kind, message)
	}
}

func TestStreamTextDeltasAndDone(t *testing.T) {
	_, body := streamOf(t,
		`{"type":"response.created","response":{"id":"resp_1"}}`,
		itemAdded(0, `{"id":"msg_1","type":"message","role":"assistant","content":[]}`),
		textDelta(0, "msg_1", "Hel"),
		textDelta(0, "msg_1", "lo"),
		itemDone(0, backendMessage("msg_1", "Hello")),
		completedEvent(""))
	wantEvents(t, body,
		messageStart("msg_TEST2"),
		textStart(0), textDeltaOut(0, "Hel"), textDeltaOut(0, "lo"), blockStop(0),
		messageDelta("end_turn", usage300), messageStop)
}

func TestStreamDoneOnlyItems(t *testing.T) {
	env, body := streamOf(t,
		itemDone(0, reasoningItem("rs_1", "thought")),
		itemDone(1, backendMessage("msg_1", "Answer")),
		completedEvent(""))
	sig := carrierSignature(env.account(), "gpt-6.3-astra", json.RawMessage(reasoningItem("rs_1", "thought")))
	wantEvents(t, body,
		messageStart("msg_TEST2"),
		thinkingStart(0), thinkingDeltaOut(0, "thought"), signatureOut(0, sig), blockStop(0),
		textStart(1), textDeltaOut(1, "Answer"), blockStop(1),
		messageDelta("end_turn", usage300), messageStop)
}

func TestStreamSummaryFromDoneEventsIgnoresStaleDelta(t *testing.T) {
	item := reasoningItem("reasoning-1", "step one", "step two")
	env, body := streamOf(t,
		itemAdded(0, `{"id":"reasoning-1","type":"reasoning","summary":[]}`),
		`{"type":"response.reasoning_summary_text.delta","item_id":"reasoning-1","summary_index":0,"delta":"partial"}`,
		summaryDone("reasoning-1", 0, "step one"),
		summaryDone("reasoning-1", 1, "step two"),
		itemDone(0, item),
		itemAdded(1, `{"id":"message-1","type":"message","role":"assistant","content":[]}`),
		summaryDone("reasoning-1", 2, "late step"),
		textDelta(1, "message-1", "Done"),
		itemDone(1, backendMessage("message-1", "Done")),
		completedEvent(""))
	sig := carrierSignature(env.account(), "gpt-6.3-astra", json.RawMessage(item))
	wantEvents(t, body,
		messageStart("msg_TEST2"),
		thinkingStart(0), thinkingDeltaOut(0, "step one"), thinkingDeltaOut(0, "\n\nstep two"), signatureOut(0, sig), blockStop(0),
		textStart(1), textDeltaOut(1, "Done"), blockStop(1),
		messageDelta("end_turn", usage300), messageStop)
}

func TestStreamRepeatedSummaryDoneIsIgnored(t *testing.T) {
	item := reasoningItem("rs_1", "once")
	env, body := streamOf(t,
		itemAdded(0, `{"id":"rs_1","type":"reasoning","summary":[]}`),
		summaryDone("rs_1", 0, "once"),
		summaryDone("rs_1", 0, "once"),
		itemDone(0, item),
		completedEvent(""))
	sig := carrierSignature(env.account(), "gpt-6.3-astra", json.RawMessage(item))
	wantEvents(t, body,
		messageStart("msg_TEST2"),
		thinkingStart(0), thinkingDeltaOut(0, "once"), signatureOut(0, sig), blockStop(0),
		messageDelta("end_turn", usage300), messageStop)
}

func TestStreamReasoningDoneEmitsUnsentSummaries(t *testing.T) {
	item := reasoningItem("rs_1", "first", "second")
	env, body := streamOf(t,
		itemAdded(0, `{"id":"rs_1","type":"reasoning","summary":[]}`),
		summaryDone("rs_1", 0, "first"),
		itemDone(0, item),
		completedEvent(""))
	sig := carrierSignature(env.account(), "gpt-6.3-astra", json.RawMessage(item))
	wantEvents(t, body,
		messageStart("msg_TEST2"),
		thinkingStart(0), thinkingDeltaOut(0, "first"), thinkingDeltaOut(0, "\n\nsecond"), signatureOut(0, sig), blockStop(0),
		messageDelta("end_turn", usage300), messageStop)
}

func TestStreamEmptyReasoningKeepsSignature(t *testing.T) {
	item := reasoningItem("rs_1")
	env, body := streamOf(t,
		itemAdded(0, `{"id":"rs_1","type":"reasoning","summary":[]}`),
		itemDone(0, item),
		completedEvent(""))
	sig := carrierSignature(env.account(), "gpt-6.3-astra", json.RawMessage(item))
	wantEvents(t, body,
		messageStart("msg_TEST2"),
		thinkingStart(0), signatureOut(0, sig), blockStop(0),
		messageDelta("end_turn", usage300), messageStop)
}

func TestStreamFinalTextExtendingStreamedTextSendsRemainder(t *testing.T) {
	_, body := streamOf(t,
		itemAdded(0, `{"id":"msg_1","type":"message","role":"assistant","content":[]}`),
		textDelta(0, "msg_1", "Hel"),
		itemDone(0, backendMessage("msg_1", "Hello")),
		completedEvent(""))
	wantEvents(t, body,
		messageStart("msg_TEST2"),
		textStart(0), textDeltaOut(0, "Hel"), textDeltaOut(0, "lo"), blockStop(0),
		messageDelta("end_turn", usage300), messageStop)
}

func TestStreamFinalTextContradictingStreamedTextFails(t *testing.T) {
	_, body := streamOf(t,
		itemAdded(0, `{"id":"msg_1","type":"message","role":"assistant","content":[]}`),
		textDelta(0, "msg_1", "Hello"),
		itemDone(0, backendMessage("msg_1", "Goodbye")),
		completedEvent(""))
	wantEvents(t, body,
		messageStart("msg_TEST2"),
		textStart(0), textDeltaOut(0, "Hello"),
		`error {"type":"error","error":{"type":"invalid_request_error","message":"Astra returned an unusable response (final text contradicts streamed text)."}}`)
}

func TestStreamRefusalIsPolicyRefusal(t *testing.T) {
	env := newTestEnv(t, sse(
		itemDone(0, `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"refusal","refusal":"no"}]}`),
		completedEvent("")))
	wantFailure(t, env.post(t, "/v1/messages", plainRequest), 400, "invalid_request_error", "Astra declined this request (refusal).")
}

func TestStreamToolCallIsSentOnlyAtCompleted(t *testing.T) {
	_, body := streamOf(t,
		itemAdded(0, `{"id":"fc_1","type":"function_call","name":"Read","arguments":"","call_id":"call_1"}`),
		`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_1","delta":"{\"path\":"}`,
		`{"type":"response.function_call_arguments.delta","output_index":0,"item_id":"fc_1","delta":"\"a\"}"}`,
		itemDone(0, callItem("call_1", "Read", `{"path":"a"}`)),
		completedEvent(""))
	wantEvents(t, body,
		messageStart("msg_TEST2"),
		blockStart(0, `{"type":"tool_use","id":"call_1","name":"Read","input":{}}`),
		blockDelta(0, `{"type":"input_json_delta","partial_json":"{\"path\":\"a\"}"}`),
		blockStop(0),
		messageDelta("tool_use", usage300), messageStop)
}

func TestStreamEmptyToolArgumentsBecomeEmptyObject(t *testing.T) {
	_, body := streamOf(t,
		itemDone(0, callItem("call_1", "Now", "")),
		completedEvent(""))
	if !strings.Contains(body, `{"type":"input_json_delta","partial_json":"{}"}`) {
		t.Fatal(body)
	}
}

func TestStreamToolArgumentsThatAreNotAnObjectFail(t *testing.T) {
	env := newTestEnv(t, sse(itemDone(0, callItem("call_1", "Read", `[1]`)), completedEvent("")))
	wantFailure(t, env.post(t, "/v1/messages", plainRequest), 500, "api_error", "Astra returned invalid tool arguments.")
}

func TestStreamEOFAfterFunctionCallDoneSendsNoToolUse(t *testing.T) {
	env := newTestEnv(t, sse(itemDone(0, callItem("call_1", "Read", `{}`))))
	wantFailure(t, env.post(t, "/v1/messages", plainRequest), 500, "api_error", "stream closed before response.completed")
}

func TestStreamIncompleteInterruptedDiscardsToolCall(t *testing.T) {
	env := newTestEnv(t, sse(
		itemDone(0, callItem("call_1", "Read", `{}`)),
		`{"type":"response.incomplete","response":{"id":"resp_1","status":"incomplete","incomplete_details":{"reason":"interrupted"}}}`))
	wantFailure(t, env.post(t, "/v1/messages", plainRequest), 500, "api_error", "Astra stopped before finishing the response (interrupted).")
}

func TestStreamIncompleteMaxOutputTokensIsUnusable(t *testing.T) {
	env := newTestEnv(t, sse(`{"type":"response.incomplete","response":{"incomplete_details":{"reason":"max_output_tokens"}}}`))
	wantFailure(t, env.post(t, "/v1/messages", plainRequest), 400, "invalid_request_error", "Astra returned an unusable response (max_output_tokens).")
}

func TestStreamIncompleteContentFilterIsPolicyRefusal(t *testing.T) {
	env := newTestEnv(t, sse(`{"type":"response.incomplete","response":{"incomplete_details":{"reason":"content_filter"}}}`))
	wantFailure(t, env.post(t, "/v1/messages", plainRequest), 400, "invalid_request_error", "Astra declined this request (content_filter).")
}

func TestStreamCreatedThenFailedContextLengthIsHTTP400(t *testing.T) {
	env := newTestEnv(t, sse(
		`{"type":"response.created","response":{"id":"resp_1"}}`,
		`{"type":"response.failed","sequence_number":4,"response":{"id":"resp_1","status":"failed","error":{"type":"invalid_request_error","param":"input","code":"context_length_exceeded","message":"Your input exceeds the context window of this model."}}}`))
	wantFailure(t, env.post(t, "/v1/messages", plainRequest), 400, "invalid_request_error", "prompt is too long: 869820 tokens > 828400 maximum")
}

func TestStreamFailedWithOtherCodeIsAPIError(t *testing.T) {
	env := newTestEnv(t, sse(`{"type":"response.failed","response":{"error":{"code":"server_error","message":"secret detail"}}}`))
	wantFailure(t, env.post(t, "/v1/messages", plainRequest), 500, "api_error", "Astra backend request failed (server_error).")
}

func TestStreamTerminalErrorEventIsClassified(t *testing.T) {
	env := newTestEnv(t, sse(`{"type":"error","error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"x"}}`, completedEvent("")))
	wantFailure(t, env.post(t, "/v1/messages", plainRequest), 400, "invalid_request_error", "prompt is too long: 869820 tokens > 828400 maximum")
}

func TestStreamUnknownErrorEventIsIgnoredWhenCompleted(t *testing.T) {
	_, body := streamOf(t,
		`{"type":"error","error":{"code":"something_new","message":"x"}}`,
		itemDone(0, backendMessage("msg_1", "ok")),
		completedEvent(""))
	if !strings.Contains(body, messageStop[len("message_stop "):]) {
		t.Fatal(body)
	}
}

func TestStreamRememberedErrorDecidesEOF(t *testing.T) {
	env := newTestEnv(t, sse(`{"type":"error","error":{"type":"invalid_request_error","code":"validation_error","message":"No tool output found"}}`))
	wantFailure(t, env.post(t, "/v1/messages", plainRequest), 500, "api_error", "Astra backend request failed (validation_error).")
}

func TestStreamUnknownOutputItemsAreIgnored(t *testing.T) {
	_, body := streamOf(t,
		itemAdded(0, `{"id":"ws_1","type":"web_search_call"}`),
		itemDone(0, `{"id":"ws_1","type":"web_search_call","status":"completed"}`),
		itemDone(1, backendMessage("msg_1", "ok")),
		completedEvent(""))
	wantEvents(t, body,
		messageStart("msg_TEST2"),
		textStart(0), textDeltaOut(0, "ok"), blockStop(0),
		messageDelta("end_turn", usage300), messageStop)
}

func TestStreamUsageExample(t *testing.T) {
	_, body := streamOf(t, itemDone(0, backendMessage("msg_1", "ok")), completedEvent(usage1000))
	if !strings.Contains(body, `"usage":`+usage300+`}`) {
		t.Fatal(body)
	}
}

func TestStreamUsageAbsentUsesEstimateAndOutputBytes(t *testing.T) {
	_, body := streamOf(t, itemDone(0, backendMessage("msg_1", "twelve bytes")), `{"type":"response.completed","response":{"id":"r"}}`)
	want := `"usage":{"input_tokens":` + itoa(estimateBody(t, plainRequest)) + `,"output_tokens":3,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`
	if !strings.Contains(body, want) {
		t.Fatalf("%s\nwant %s", body, want)
	}
}

const usageStep = `{"input_tokens":%d,"input_tokens_details":{"cached_tokens":0,"cache_write_tokens":0},"output_tokens":10}`

func continuation(text string, input int) func(http.ResponseWriter, *http.Request) {
	return sse(
		itemDone(0, reasoningItem("rs_"+text, "thinking "+text)),
		itemDone(1, backendMessage("msg_"+text, text)),
		endTurnFalse(strings.Replace(usageStep, "%d", itoa(input), 1)))
}

func TestStreamThreeContinuationsAreOneMessage(t *testing.T) {
	env := newTestEnv(t,
		continuation("one", 100),
		continuation("two", 200),
		continuation("three", 300),
		sse(itemDone(0, backendMessage("msg_four", "four")), completedEvent(strings.Replace(usageStep, "%d", "400", 1))))
	w := env.post(t, "/v1/messages", plainRequest)
	events := readEvents(t, w.Body.String())
	count := map[string]int{}
	for _, e := range events {
		count[e.Name]++
	}
	if count["message_start"] != 1 || count["message_delta"] != 1 || count["message_stop"] != 1 || count["content_block_start"] != 7 {
		t.Fatalf("events %v", count)
	}
	if last := events[len(events)-2]; last.Data != `{"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":400,"output_tokens":40,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}` {
		t.Fatal(last.Data)
	}
}

func TestStreamContinuationAppendsItemsInTranslatorForm(t *testing.T) {
	env := newTestEnv(t,
		continuation("one", 100),
		sse(itemDone(0, backendMessage("msg_two", "two")), completedEvent("")))
	env.post(t, "/v1/messages", plainRequest)
	posts := env.codex.posts()
	if len(posts) != 2 {
		t.Fatalf("%d requests", len(posts))
	}
	var first, second struct{ Input []json.RawMessage }
	json.Unmarshal(posts[0].Body, &first)
	json.Unmarshal(posts[1].Body, &second)
	want := append(append([]json.RawMessage{}, first.Input...),
		json.RawMessage(reasoningItem("rs_one", "thinking one")),
		assistantTextItem("one", phaseCommentary))
	if string(encodeJSON(second.Input)) != string(encodeJSON(want)) {
		t.Fatalf("input\n%s\nwant\n%s", encodeJSON(second.Input), encodeJSON(want))
	}
	for _, name := range []string{"Session-Id", "Thread-Id", "X-Client-Request-Id"} {
		if posts[0].Header.Get(name) != posts[1].Header.Get(name) {
			t.Fatalf("%s changed across continuation", name)
		}
	}
}

func TestStreamContinuationFailureIsAFailureOfTheResponse(t *testing.T) {
	env := newTestEnv(t, continuation("one", 100), status(500, `{"error":{"code":"server_error"}}`))
	body := env.post(t, "/v1/messages", plainRequest).Body.String()
	events := readEvents(t, body)
	last := events[len(events)-1]
	if last.Name != "error" || last.Data != `{"type":"error","error":{"type":"api_error","message":"Astra backend request failed (server_error)."}}` || strings.Contains(body, "message_delta") {
		t.Fatal(body)
	}
}

func TestStreamMoreThanEightContinuationsIsUnusable(t *testing.T) {
	var responses []func(http.ResponseWriter, *http.Request)
	for i := 0; i < 9; i++ {
		responses = append(responses, continuation("n"+itoa(i), 10))
	}
	env := newTestEnv(t, responses...)
	body := env.post(t, "/v1/messages", plainRequest).Body.String()
	if !strings.HasSuffix(strings.TrimSpace(body), `{"type":"error","error":{"type":"invalid_request_error","message":"Astra returned an unusable response (more than 8 continuations)."}}`) || len(env.codex.posts()) != 9 {
		t.Fatal(body)
	}
}

func TestStreamIdleBackendIsAnAPIError(t *testing.T) {
	release := make(chan struct{})
	env := newTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	defer close(release)
	env.gateway.idle = 100 * time.Millisecond
	wantFailure(t, env.post(t, "/v1/messages", plainRequest), 500, "api_error", "Astra stream was idle for too long.")
}

func TestStreamCommentsKeepTheStreamAlive(t *testing.T) {
	env := newTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		for i := 0; i < 4; i++ {
			w.Write([]byte(": keepalive\n\n"))
			w.(http.Flusher).Flush()
			time.Sleep(60 * time.Millisecond)
		}
		sse(itemDone(0, backendMessage("msg_1", "ok")), completedEvent(""))(w, r)
	})
	env.gateway.idle = 150 * time.Millisecond
	if w := env.post(t, "/v1/messages", plainRequest); !strings.Contains(w.Body.String(), "message_stop") {
		t.Fatal(w.Body.String())
	}
}

func TestNonStreamingResponseIsAssembledMessage(t *testing.T) {
	item := reasoningItem("rs_1", "plan")
	env := newTestEnv(t, sse(
		itemDone(0, item),
		itemAdded(1, `{"id":"msg_1","type":"message","role":"assistant","content":[]}`),
		textDelta(1, "msg_1", "Let me look."),
		itemDone(1, backendMessage("msg_1", "Let me look.")),
		itemDone(2, callItem("call_1", "Read", `{"path":"a"}`)),
		completedEvent("")))
	w := env.post(t, "/v1/messages", plainNoStream)
	sig := carrierSignature(env.account(), "gpt-6.3-astra", json.RawMessage(item))
	want := `{"id":"msg_TEST2","type":"message","role":"assistant","model":"gpt-6.3-astra","content":[{"type":"thinking","thinking":"plan","signature":"` + sig + `"},{"type":"text","text":"Let me look."},{"type":"tool_use","id":"call_1","name":"Read","input":{"path":"a"}}],"stop_reason":"tool_use","stop_sequence":null,"usage":` + usage300 + `}`
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != want || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("%d %s\nwant %s", w.Code, w.Body.String(), want)
	}
}

func TestNonStreamingFailureIsHTTPStatus(t *testing.T) {
	env := newTestEnv(t, sse(itemAdded(0, `{"id":"msg_1","type":"message","role":"assistant","content":[]}`), textDelta(0, "msg_1", "partial")))
	wantFailure(t, env.post(t, "/v1/messages", plainNoStream), 500, "api_error", "stream closed before response.completed")
}
