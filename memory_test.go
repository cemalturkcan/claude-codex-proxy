package main

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

const (
	loopKey         = "sess/agent1"
	engineStream    = `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}],"stream":true}`
	engineDuplicate = `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}],"stream":false}` + " \t \t  \t"
)

func committedThen(events ...string) func(http.ResponseWriter, *http.Request) {
	return sse(append([]string{itemAdded(0, `{"id":"msg_1","type":"message","role":"assistant","content":[]}`), textDelta(0, "msg_1", "partial")}, events...)...)
}

var committedOverflow = committedThen(`{"type":"response.failed","response":{"error":{"code":"context_length_exceeded"}}}`)

func (e *testGatewayEnv) postLoop(t *testing.T, body string, extra ...string) *httpResult {
	t.Helper()
	w := e.post(t, "/v1/messages", body, append([]string{"x-astra-cache-key", "sess", "x-astra-loop-key", loopKey}, extra...)...)
	return &httpResult{w.Code, w.Header(), w.Body.String()}
}

type httpResult struct {
	code   int
	header http.Header
	body   string
}

func lastEvent(t *testing.T, body string) sentEvent {
	t.Helper()
	events := readEvents(t, body)
	if len(events) == 0 {
		t.Fatalf("no events in %q", body)
	}
	return events[len(events)-1]
}

const overflowJSON = `{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 869820 tokens > 828400 maximum"}}`

func TestPostCommitNonRetryableFailureIsAnSSEInvalidRequestError(t *testing.T) {
	env := newTestEnv(t, committedOverflow)
	got := lastEvent(t, env.postLoop(t, engineStream).body)
	if got.Name != "error" || got.Data != overflowJSON {
		t.Fatal(got)
	}
}

func TestPostCommitOverloadIsAnSSEOverloadedError(t *testing.T) {
	env := newTestEnv(t, committedThen(`{"type":"response.failed","response":{"error":{"code":"server_is_overloaded"}}}`))
	got := lastEvent(t, env.postLoop(t, engineStream).body)
	if got.Data != `{"type":"error","error":{"type":"overloaded_error","message":"Astra backend is overloaded (server_is_overloaded)."}}` {
		t.Fatal(got)
	}
}

func TestPostCommitModelNotFoundIsAnSSEInvalidRequestError(t *testing.T) {
	env := newTestEnv(t, committedThen(`{"type":"response.failed","response":{"error":{"code":"model_not_found"}}}`))
	got := lastEvent(t, env.postLoop(t, engineStream).body)
	if got.Data != `{"type":"error","error":{"type":"invalid_request_error","message":"Model gpt-6.3-astra is not available for this ChatGPT account."}}` {
		t.Fatal(got)
	}
}

func TestDuplicateOfPostCommitFailureGetsTheSameVerdict(t *testing.T) {
	env := newTestEnv(t, committedOverflow)
	env.postLoop(t, engineStream)
	got := env.postLoop(t, engineDuplicate)
	if got.code != 400 || strings.TrimSpace(got.body) != overflowJSON {
		t.Fatal(got.code, got.body)
	}
}

func TestDuplicateOfPostCommitFailureCallsNoBackend(t *testing.T) {
	env := newTestEnv(t, committedOverflow)
	env.postLoop(t, engineStream)
	env.postLoop(t, engineDuplicate)
	if n := len(env.codex.posts()); n != 1 {
		t.Fatalf("%d backend requests", n)
	}
}

func TestDuplicateOfPostCommitModelNotFoundGetsItsStatus(t *testing.T) {
	env := newTestEnv(t, committedThen(`{"type":"response.failed","response":{"error":{"code":"model_not_found"}}}`))
	env.postLoop(t, engineStream)
	if got := env.postLoop(t, engineDuplicate); got.code != 404 || !strings.Contains(got.body, `"type":"not_found_error"`) {
		t.Fatal(got.code, got.body)
	}
}

func TestRememberedFailureIsDeliveredOnce(t *testing.T) {
	env := newTestEnv(t, committedOverflow, okText)
	env.postLoop(t, engineStream)
	env.postLoop(t, engineDuplicate)
	if got := env.postLoop(t, engineDuplicate); got.code != 200 {
		t.Fatal(got.code, got.body)
	}
}

func TestRememberedFailureHoldsForUnderTwoMinutes(t *testing.T) {
	env := newTestEnv(t, committedOverflow)
	env.postLoop(t, engineStream)
	env.clock.advance(2*time.Minute - time.Second)
	if got := env.postLoop(t, engineDuplicate); got.code != 400 {
		t.Fatal(got.code, got.body)
	}
}

func TestRememberedFailureExpiresAfterTwoMinutes(t *testing.T) {
	env := newTestEnv(t, committedOverflow, okText)
	env.postLoop(t, engineStream)
	env.clock.advance(2 * time.Minute)
	if got := env.postLoop(t, engineDuplicate); got.code != 200 {
		t.Fatal(got.code, got.body)
	}
}

func TestRetryablePostCommitFailureIsNotRemembered(t *testing.T) {
	env := newTestEnv(t, committedThen(`{"type":"response.failed","response":{"error":{"code":"server_error"}}}`), okText)
	env.postLoop(t, engineStream)
	if got := env.postLoop(t, engineDuplicate); got.code != 200 {
		t.Fatal(got.code, got.body)
	}
}

func TestPreCommitFailureIsNotRemembered(t *testing.T) {
	env := newTestEnv(t, failedWith(codeJSON("context_length_exceeded")), okText)
	env.postLoop(t, engineStream)
	if got := env.postLoop(t, engineDuplicate); got.code != 200 {
		t.Fatal(got.code, got.body)
	}
}

func TestRememberedFailureNeedsTheSameLoopKey(t *testing.T) {
	env := newTestEnv(t, committedOverflow, okText)
	env.postLoop(t, engineStream)
	w := env.post(t, "/v1/messages", engineDuplicate, "x-astra-cache-key", "sess", "x-astra-loop-key", "sess/other")
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestRememberedFailureNeedsTheSameBody(t *testing.T) {
	env := newTestEnv(t, committedOverflow, okText)
	env.postLoop(t, engineStream)
	if got := env.postLoop(t, strings.Replace(engineDuplicate, `"hi"`, `"hello"`, 1)); got.code != 200 {
		t.Fatal(got.code, got.body)
	}
}

func TestRememberedFailureMatchesAcrossWhitespaceAndStreamKey(t *testing.T) {
	env := newTestEnv(t, committedOverflow)
	env.postLoop(t, engineStream)
	spaced := "\n" + `{"model": "gpt-6.3-astra", "stream" :false, "messages": [ {"role":"user", "content":"hi"} ] }` + "  \t\n"
	if got := env.postLoop(t, spaced); got.code != 400 {
		t.Fatal(got.code, got.body)
	}
}

func TestRememberedFailureNeedsTheSameKeyOrder(t *testing.T) {
	env := newTestEnv(t, committedOverflow, okText)
	env.postLoop(t, engineStream)
	if got := env.postLoop(t, `{"messages":[{"role":"user","content":"hi"}],"model":"gpt-6.3-astra","stream":false}`); got.code != 200 {
		t.Fatal(got.code, got.body)
	}
}

func TestRememberedFailureIsNotGivenToAStreamingRequest(t *testing.T) {
	env := newTestEnv(t, committedOverflow, okText)
	env.postLoop(t, engineStream)
	if got := env.postLoop(t, engineStream); !strings.Contains(got.body, "message_stop") {
		t.Fatal(got.body)
	}
}

func TestStreamingRequestLeavesTheRememberedFailureForTheDuplicate(t *testing.T) {
	env := newTestEnv(t, committedOverflow, okText)
	env.postLoop(t, engineStream)
	env.postLoop(t, engineStream)
	if got := env.postLoop(t, engineDuplicate); got.code != 400 {
		t.Fatal(got.code, got.body)
	}
}

func TestRememberedFailureBelongsToTheIdentity(t *testing.T) {
	env := newTestEnv(t, committedOverflow, okText)
	env.postLoop(t, engineStream)
	writeAuthFile(t, env.auth.path, newTestLogin(t).document())
	if got := env.postLoop(t, engineDuplicate); got.code != 200 {
		t.Fatal(got.code, got.body)
	}
}

func limitInContinuation(t *testing.T) *testGatewayEnv {
	t.Helper()
	env := newTestEnv(t, continuation("one", 100), usageLimit(3*time.Hour))
	env.postLoop(t, engineStream)
	return env
}

func TestContinuationUsageLimitIsAnSSEError(t *testing.T) {
	env := newTestEnv(t, continuation("one", 100), usageLimit(3*time.Hour))
	got := lastEvent(t, env.postLoop(t, engineStream).body)
	if got.Name != "error" || got.Data != `{"type":"error","error":{"type":"invalid_request_error","message":"`+untilAfter(3*time.Hour)+`"}}` {
		t.Fatal(got)
	}
}

func TestContinuationUsageLimitDuplicateGetsLimitResetHeader(t *testing.T) {
	env := limitInContinuation(t)
	got := env.postLoop(t, engineDuplicate)
	if got.code != 400 || got.header.Get("x-astra-limit-reset") != unixAfter(3*time.Hour) {
		t.Fatal(got.code, got.header, got.body)
	}
}

func TestContinuationUsageLimitDuplicateGetsTheLimitMessage(t *testing.T) {
	env := limitInContinuation(t)
	got := env.postLoop(t, engineDuplicate)
	if strings.TrimSpace(got.body) != `{"type":"error","error":{"type":"invalid_request_error","message":"`+untilAfter(3*time.Hour)+`"}}` {
		t.Fatal(got.body)
	}
}

func TestContinuationUsageLimitSetsTheQuota(t *testing.T) {
	env := limitInContinuation(t)
	got := env.postLoop(t, engineStream)
	if got.code != 400 || got.header.Get("x-astra-limit-reset") != unixAfter(3*time.Hour) {
		t.Fatal(got.code, got.body)
	}
}

func TestBodyHashIgnoresStreamAndOuterWhitespace(t *testing.T) {
	a, okA := parseRequest([]byte(` {"a":1,"stream":true,"b":[1, 2]}`))
	b, okB := parseRequest([]byte(`{"a": 1, "b":[1,2], "stream": false}` + "\t\t "))
	if !okA || !okB || a.hash != b.hash {
		t.Fatal(a.hash, b.hash)
	}
}

func TestBodyHashReportsExplicitStreamFalse(t *testing.T) {
	if p, _ := parseRequest([]byte(`{"a":1,"stream":false}`)); !p.streamFalse {
		t.Fatal("stream false not seen")
	}
}

func TestBodyHashTreatsAbsentStreamAsNotFalse(t *testing.T) {
	if p, _ := parseRequest([]byte(`{"a":1}`)); p.streamFalse {
		t.Fatal("absent stream read as false")
	}
}

func engineBody(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "engine", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func bodyHash(t *testing.T, body string) [32]byte {
	t.Helper()
	parsed, ok := parseRequest([]byte(body))
	if !ok {
		t.Fatal("body not parsed")
	}
	return parsed.hash
}

func TestBodyHashLeavesOutTheBillingHeaderBlock(t *testing.T) {
	if bodyHash(t, engineBody(t, "billing-stream")) != bodyHash(t, engineBody(t, "billing-duplicate")) {
		t.Fatal("stream request and its duplicate hash differently")
	}
}

func TestBodyHashKeepsOtherSystemBlocks(t *testing.T) {
	a := `{"system":[{"type":"text","text":"x-anthropic-billing-header: cch=1;"},{"type":"text","text":"one"}],"messages":[]}`
	b := `{"system":[{"type":"text","text":"x-anthropic-billing-header: cch=1;"},{"type":"text","text":"two"}],"messages":[]}`
	if bodyHash(t, a) == bodyHash(t, b) {
		t.Fatal("different system prompts hash alike")
	}
}

func asCreate(body string) string {
	return regexp.MustCompile(`"thread":\{[^}]*\}`).ReplaceAllString(body, `"thread":{"type":"create"}`)
}

func TestDuplicateWithAnotherBillingHeaderGetsTheRememberedVerdict(t *testing.T) {
	env := newTestEnv(t, committedOverflow, okText)
	env.postLoop(t, asCreate(engineBody(t, "billing-stream")))
	if got := env.postLoop(t, asCreate(engineBody(t, "billing-duplicate"))); got.code != 400 {
		t.Fatalf("duplicate got %d", got.code)
	}
}

func TestStreamNullDoesNotAllowDetaching(t *testing.T) {
	parsed, ok := parseRequest([]byte(`{"model":"m","messages":[],"stream":null}`))
	if !ok || parsed.streamFalse {
		t.Fatalf("parsed=%v streamFalse=%v", ok, parsed.streamFalse)
	}
}

func TestDuplicateGetsItsRememberedFailureWhileTheAccountIsLimited(t *testing.T) {
	env := newTestEnv(t, committedOverflow, usageLimit(3*time.Hour))
	env.postLoop(t, engineStream)
	env.post(t, "/v1/messages", plainRequest)
	if got := env.postLoop(t, engineDuplicate); strings.TrimSpace(got.body) != overflowJSON {
		t.Fatal(got.code, got.body)
	}
}
