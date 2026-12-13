package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func itoa(n int) string { return strconv.Itoa(n) }

func estimateBody(t *testing.T, body string) int {
	t.Helper()
	parsed, ok := parseRequest([]byte(body))
	if !ok {
		t.Fatal("unparsable body")
	}
	return requestEstimate(parsed.Request)
}

var okText = sse(itemDone(0, backendMessage("msg_1", "ok")), completedEvent(""))

func TestUnknownRouteIsNotFound(t *testing.T) {
	env := newTestEnv(t)
	wantFailure(t, env.post(t, "/v1/models", ""), 404, "not_found_error", "Not found.")
}

func TestGetOnMessagesIsNotFound(t *testing.T) {
	env := newTestEnv(t)
	w := httptest.NewRecorder()
	env.gateway.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://astra.local/v1/messages", nil))
	wantFailure(t, w, 404, "not_found_error", "Not found.")
}

func TestMessagesRouteAcceptsQueryString(t *testing.T) {
	env := newTestEnv(t, okText)
	if w := env.post(t, "/v1/messages?beta=true", plainRequest); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestCountTokensAnswersEstimateWithoutBackend(t *testing.T) {
	env := newTestEnv(t)
	w := env.post(t, "/v1/messages/count_tokens?beta=true", plainRequest)
	if w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"input_tokens":`+itoa(estimateBody(t, plainRequest))+`}` || len(env.codex.requests) != 0 {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestThreadContinueIsThreadNotFound(t *testing.T) {
	env := newTestEnv(t)
	w := env.post(t, "/v1/messages", `{"model":"gpt-6.3-astra","stream":true,"thread":{"type":"continue","previous_message_id":"msg_1"},"messages":[{"role":"user","content":"two"}]}`)
	want := "{\"type\":\"error\",\"error\":{\"type\":\"not_found_error\",\"message\":\"No thread state was found for the requested `previous_message_id`. Replay the full conversation with `thread: {\\\"type\\\": \\\"create\\\"}` to start a new Thread.\",\"details\":{\"error_code\":\"thread_not_found\"}}}"
	if w.Code != 404 || strings.TrimSpace(w.Body.String()) != want || len(env.codex.requests) != 0 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}

func TestThreadCreateIsAFullRequest(t *testing.T) {
	env := newTestEnv(t, okText)
	if w := env.post(t, "/v1/messages", `{"model":"gpt-6.3-astra","stream":true,"thread":{"type":"create"},"messages":[{"role":"user","content":"one"}]}`); w.Code != 200 || len(env.codex.posts()) != 1 {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestGzipBodyIsDecoded(t *testing.T) {
	env := newTestEnv(t, okText)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.Write([]byte(plainRequest))
	zw.Close()
	r := httptest.NewRequest(http.MethodPost, "http://astra.local/v1/messages", &buf)
	r.Header.Set("Content-Encoding", "gzip")
	w := httptest.NewRecorder()
	env.gateway.ServeHTTP(w, r)
	if w.Code != 200 || len(env.codex.posts()) != 1 {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestTrailingWhitespacePaddingIsAccepted(t *testing.T) {
	env := newTestEnv(t, okText)
	padded := plainRequest + strings.Repeat(" \t", 90)
	if w := env.post(t, "/v1/messages", padded); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestInvalidBodyIsBadRequest(t *testing.T) {
	env := newTestEnv(t)
	wantFailure(t, env.post(t, "/v1/messages", `{"model":`), 400, "invalid_request_error", "Invalid Messages request body.")
}

func TestResponseHeaders(t *testing.T) {
	env := newTestEnv(t, okText)
	w := env.post(t, "/v1/messages", plainRequest)
	if w.Header().Get("request-id") != "req_TEST1" || w.Header().Get("x-astra-version") != version || w.Header().Get("x-astra-account") != env.account() || w.Header().Get("Content-Type") != "text/event-stream" {
		t.Fatal(w.Header())
	}
}

func TestGeneratedIDsAreBase62(t *testing.T) {
	id := randomID("msg_")
	if !regexp.MustCompile(`^msg_[0-9A-Za-z]{24}$`).MatchString(id) || id == randomID("msg_") {
		t.Fatal(id)
	}
}

func TestBackendRequestHeaders(t *testing.T) {
	env := newTestEnv(t, okText)
	env.post(t, "/v1/messages", plainRequest, "x-astra-cache-key", "s1", "x-astra-loop-key", "s1/a1")
	h := env.codex.posts()[0].Header
	want := map[string]string{
		"Authorization":                          "Bearer " + env.login.Access,
		"Chatgpt-Account-Id":                     env.login.AccountID,
		"Originator":                             "codex_cli_rs",
		"Version":                                "0.177.4",
		"Accept":                                 "text/event-stream",
		"Content-Type":                           "application/json",
		"Session-Id":                             uuidV5("s1"),
		"Thread-Id":                              uuidV5("s1/a1"),
		"X-Client-Request-Id":                    uuidV5("s1/a1"),
		"X-Openai-Internal-Codex-Responses-Lite": "true",
	}
	for name, value := range want {
		if h.Get(name) != value {
			t.Errorf("%s = %q, want %q", name, h.Get(name), value)
		}
	}
	if !regexp.MustCompile(`^codex_cli_rs/0\.177\.4 \(Linux [^;]+; (x86_64|aarch64)\) unknown$`).MatchString(h.Get("User-Agent")) {
		t.Errorf("User-Agent %q", h.Get("User-Agent"))
	}
	for name := range h {
		if strings.HasPrefix(strings.ToLower(name), "x-codex") || name == "X-Openai-Fedramp" {
			t.Errorf("unexpected header %s", name)
		}
	}
}

func TestFedrampAccountSendsFedrampHeader(t *testing.T) {
	env := newTestEnv(t, okText)
	l := env.login
	l.Fedramp = true
	l.ID = l.idToken(t)
	writeAuthFile(t, env.auth.path, l.document())
	env.post(t, "/v1/messages", plainRequest)
	if env.codex.posts()[0].Header.Get("X-Openai-Fedramp") != "true" {
		t.Fatal("missing fedramp header")
	}
}

func TestCacheKeyMapsToSessionIDAndPromptCacheKey(t *testing.T) {
	env := newTestEnv(t, okText)
	env.post(t, "/v1/messages", plainRequest, "x-astra-cache-key", "sess", "x-astra-loop-key", "sess")
	var body struct {
		Key string `json:"prompt_cache_key"`
	}
	json.Unmarshal(env.codex.posts()[0].Body, &body)
	if body.Key != uuidV5("sess") || env.codex.posts()[0].Header.Get("Session-Id") != uuidV5("sess") {
		t.Fatal(body.Key)
	}
}

func TestForkSharesCacheIDWithOwnThreadID(t *testing.T) {
	env := newTestEnv(t, okText, okText)
	env.post(t, "/v1/messages", plainRequest, "x-astra-cache-key", "sess", "x-astra-loop-key", "sess")
	env.post(t, "/v1/messages", plainRequest, "x-astra-cache-key", "sess", "x-astra-loop-key", "sess/fork1")
	a, b := env.codex.posts()[0].Header, env.codex.posts()[1].Header
	if a.Get("Session-Id") != b.Get("Session-Id") || a.Get("Thread-Id") == b.Get("Thread-Id") {
		t.Fatal(a, b)
	}
}

func TestMissingKeysUseOneRandomUUIDForBoth(t *testing.T) {
	env := newTestEnv(t, okText, okText)
	env.post(t, "/v1/messages", plainRequest)
	env.post(t, "/v1/messages", plainRequest)
	a, b := env.codex.posts()[0].Header, env.codex.posts()[1].Header
	uuid := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	if !uuid.MatchString(a.Get("Session-Id")) || a.Get("Session-Id") != a.Get("Thread-Id") || a.Get("Session-Id") == b.Get("Session-Id") {
		t.Fatal(a, b)
	}
}

func TestUUIDv5MatchesRFCExample(t *testing.T) {
	if got := uuidFrom([16]byte{0x6b, 0xa7, 0xb8, 0x10, 0x9d, 0xad, 0x11, 0xd1, 0x80, 0xb4, 0x00, 0xc0, 0x4f, 0xd4, 0x30, 0xc8}, "www.example.com"); got != "2ed6657d-e927-568b-95e1-2665a8aea6a2" {
		t.Fatal(got)
	}
}

func TestLiteBody(t *testing.T) {
	env := newTestEnv(t, okText)
	env.post(t, "/v1/messages", `{"model":"gpt-6.3-astra","stream":true,"system":"Be brief.","tools":[{"name":"Read","description":"Read <file> & more","input_schema":{"type": "object", "properties": {"path": {"type":"string"}}}}],"messages":[{"role":"user","content":"hi"}],"output_config":{"effort":"xhigh"}}`, "x-astra-cache-key", "k", "x-astra-loop-key", "k")
	want := `{"model":"gpt-6.3-astra","stream":true,"input":[{"type":"additional_tools","role":"developer","tools":[{"type":"namespace","name":"functions","description":"","tools":[{"type":"function","name":"Read","description":"Read <file> & more","strict":false,"parameters":{"type":"object","properties":{"path":{"type":"string"}}}}]}]},{"type":"message","role":"developer","content":[{"type":"input_text","text":"Be brief."}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}],"tool_choice":"auto","parallel_tool_calls":false,"reasoning":{"effort":"xhigh","summary":"auto","context":"all_turns"},"store":false,"stream_options":{"reasoning_summary_delivery":"sequential_cutoff"},"include":["reasoning.encrypted_content"],"prompt_cache_key":"` + uuidV5("k") + `","text":{"verbosity":"low"}}`
	if got := string(env.codex.posts()[0].Body); got != want {
		t.Fatalf("body\n%s\nwant\n%s", got, want)
	}
}

func TestClassicBody(t *testing.T) {
	env := newTestEnv(t, okText)
	env.post(t, "/v1/messages", `{"model":"gpt-classic","stream":true,"system":"S","tools":[{"name":"Read","description":"d","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`, "x-astra-cache-key", "k", "x-astra-loop-key", "k")
	post := env.codex.posts()[0]
	want := `{"model":"gpt-classic","stream":true,"input":[{"type":"message","role":"developer","content":[{"type":"input_text","text":"S"}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}],"tools":[{"type":"function","name":"Read","description":"d","strict":false,"parameters":{"type":"object"}}],"tool_choice":"auto","parallel_tool_calls":false,"reasoning":{"effort":"high","summary":"auto"},"store":false,"stream_options":{"reasoning_summary_delivery":"sequential_cutoff"},"include":["reasoning.encrypted_content"],"prompt_cache_key":"` + uuidV5("k") + `"}`
	if string(post.Body) != want || post.Header.Get("X-Openai-Internal-Codex-Responses-Lite") != "" {
		t.Fatalf("body\n%s\nwant\n%s", post.Body, want)
	}
}

func TestNoAdditionalToolsItemWithoutTools(t *testing.T) {
	env := newTestEnv(t, okText)
	env.post(t, "/v1/messages", plainRequest)
	if bytes.Contains(env.codex.posts()[0].Body, []byte("additional_tools")) || bytes.Contains(env.codex.posts()[0].Body, []byte(`"role":"developer"`)) {
		t.Fatal(string(env.codex.posts()[0].Body))
	}
}

func TestToolChoiceNone(t *testing.T) {
	env := newTestEnv(t, okText)
	env.post(t, "/v1/messages", `{"model":"gpt-6.3-astra","tool_choice":{"type":"none"},"messages":[{"role":"user","content":"hi"}]}`)
	if string(env.lastBody(t)["tool_choice"]) != `"none"` {
		t.Fatal(string(env.lastBody(t)["tool_choice"]))
	}
}

func TestToolChoiceAnyIsRejected(t *testing.T) {
	env := newTestEnv(t)
	wantFailure(t, env.post(t, "/v1/messages", `{"model":"gpt-6.3-astra","tool_choice":{"type":"any"},"messages":[{"role":"user","content":"hi"}]}`), 400, "invalid_request_error", "tool_choice any is not supported for Astra")
}

func TestToolChoiceToolIsRejected(t *testing.T) {
	env := newTestEnv(t)
	wantFailure(t, env.post(t, "/v1/messages", `{"model":"gpt-6.3-astra","tool_choice":{"type":"tool","name":"Read"},"messages":[{"role":"user","content":"hi"}]}`), 400, "invalid_request_error", "tool_choice tool is not supported for Astra")
}

func TestToolNameOutsidePatternIsRejected(t *testing.T) {
	env := newTestEnv(t)
	wantFailure(t, env.post(t, "/v1/messages", `{"model":"gpt-6.3-astra","tools":[{"name":"a.b","input_schema":{}}],"messages":[{"role":"user","content":"hi"}]}`), 400, "invalid_request_error", `Tool name "a.b" is not supported by Astra.`)
}

func TestEffortAbsentOrNumericIsHigh(t *testing.T) {
	for _, config := range []string{``, `,"output_config":{"effort":3}`} {
		env := newTestEnv(t, okText)
		env.post(t, "/v1/messages", `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}]`+config+`}`)
		if string(env.lastBody(t)["reasoning"]) != `{"effort":"high","summary":"auto","context":"all_turns"}` {
			t.Fatal(string(env.lastBody(t)["reasoning"]))
		}
	}
}

func TestOutputFormatJSONSchema(t *testing.T) {
	env := newTestEnv(t, okText)
	env.post(t, "/v1/messages", `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}],"output_config":{"format":{"type":"json_schema","schema":{"type": "object"}}}}`)
	if string(env.lastBody(t)["text"]) != `{"verbosity":"low","format":{"type":"json_schema","name":"codex_output_schema","strict":true,"schema":{"type":"object"}}}` {
		t.Fatal(string(env.lastBody(t)["text"]))
	}
}

func TestIgnoredTopLevelKeysDoNotReachBackend(t *testing.T) {
	env := newTestEnv(t, okText)
	env.post(t, "/v1/messages", `{"model":"gpt-6.3-astra","max_tokens":5,"thinking":{"type":"adaptive"},"context_management":{},"metadata":{"user_id":"u"},"stop_sequences":["x"],"novel":1,"messages":[{"role":"user","content":"hi"}]}`)
	body := env.lastBody(t)
	for _, key := range []string{"max_tokens", "thinking", "context_management", "metadata", "stop_sequences", "novel"} {
		if _, ok := body[key]; ok {
			t.Errorf("%s forwarded", key)
		}
	}
}

func TestModelsReadOnceWithAccountHeaders(t *testing.T) {
	env := newTestEnv(t, okText, okText)
	env.post(t, "/v1/messages", plainRequest)
	env.post(t, "/v1/messages", plainRequest)
	reads := env.codex.modelReads()
	if len(reads) != 1 || reads[0].Method != http.MethodGet || reads[0].Query != "client_version=0.177.4" || reads[0].Header.Get("Authorization") != "Bearer "+env.login.Access || reads[0].Header.Get("Chatgpt-Account-Id") != env.login.AccountID || reads[0].Header.Get("Version") != "0.177.4" || reads[0].Header.Get("Originator") != "codex_cli_rs" {
		t.Fatal(reads)
	}
}

func TestModelsReadAgainAfterOneHour(t *testing.T) {
	env := newTestEnv(t, okText, okText)
	now := time.Now()
	env.gateway.backend.now = func() time.Time { return now }
	env.post(t, "/v1/messages", plainRequest)
	now = now.Add(61 * time.Minute)
	env.post(t, "/v1/messages", plainRequest)
	if len(env.codex.modelReads()) != 2 {
		t.Fatal(len(env.codex.modelReads()))
	}
}

func TestModelsReadFailureUsesCachedValue(t *testing.T) {
	env := newTestEnv(t, okText, okText)
	now := time.Now()
	env.gateway.backend.now = func() time.Time { return now }
	env.post(t, "/v1/messages", plainRequest)
	now = now.Add(2 * time.Hour)
	env.codex.mu.Lock()
	env.codex.models = func(w http.ResponseWriter) { w.WriteHeader(502) }
	env.codex.mu.Unlock()
	if w := env.post(t, "/v1/messages", plainRequest); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestModelsReadFailureWithoutCacheFails(t *testing.T) {
	env := newTestEnv(t)
	env.codex.models = func(w http.ResponseWriter) { w.WriteHeader(502) }
	wantFailure(t, env.post(t, "/v1/messages", plainRequest), 500, "api_error", "Astra backend request failed (http 502).")
}

func TestModelMissingFromFreshListIsNotFound(t *testing.T) {
	env := newTestEnv(t)
	wantFailure(t, env.post(t, "/v1/messages", `{"model":"gpt-unknown","messages":[{"role":"user","content":"hi"}]}`), 404, "not_found_error", "Model gpt-unknown is not available for this ChatGPT account.")
}

func TestModelsReadAgainAfterBackend404(t *testing.T) {
	env := newTestEnv(t, status(404, `{"detail":"Not Found"}`), okText)
	env.post(t, "/v1/messages", plainRequest)
	env.post(t, "/v1/messages", plainRequest)
	if len(env.codex.modelReads()) != 2 {
		t.Fatal(len(env.codex.modelReads()))
	}
}

func TestConcurrentFirstModelReadsShareOneRequest(t *testing.T) {
	release := make(chan struct{})
	env := newTestEnv(t, okText, okText, okText)
	env.codex.models = func(w http.ResponseWriter) {
		<-release
		io.WriteString(w, testModels)
	}
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			env.post(t, "/v1/messages", plainRequest)
		}()
	}
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()
	if len(env.codex.modelReads()) != 1 {
		t.Fatal(len(env.codex.modelReads()))
	}
}

func TestBackendHTTPContextLengthIsOverflow(t *testing.T) {
	env := newTestEnv(t, status(400, `{"error":{"type":"invalid_request_error","code":"context_length_exceeded","message":"too long"}}`))
	wantFailure(t, env.post(t, "/v1/messages", plainRequest), 400, "invalid_request_error", "prompt is too long: 869820 tokens > 828400 maximum")
}

func TestBackend413IsOverflow(t *testing.T) {
	env := newTestEnv(t, status(413, ``))
	wantFailure(t, env.post(t, "/v1/messages", plainRequest), 400, "invalid_request_error", "prompt is too long: 869820 tokens > 828400 maximum")
}

func TestOverflowReportsEstimateWhenLarger(t *testing.T) {
	env := newTestEnv(t, status(413, ``))
	big := `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"` + strings.Repeat("a", 4*900000) + `"}]}`
	want := estimateBody(t, big)
	if want <= 869820 {
		t.Fatal("fixture too small")
	}
	wantFailure(t, env.post(t, "/v1/messages", big), 400, "invalid_request_error", fmt.Sprintf("prompt is too long: %d tokens > 828400 maximum", want))
}

func TestBackend401IsRecoveredThenLoginExpired(t *testing.T) {
	login := newTestLogin(t)
	next := rotated(t)
	tokens := newTokenServer(t, issue(t, next))
	fx := newAuthFixture(t, login.document(), tokens.URL)
	codex := newFakeCodex(t, status(401, ``), status(401, ``))
	g := NewGateway(context.Background(), fx.store, NewBackend(context.Background(), fx.store, gatewayHTTPClient(), codex.URL), nil)
	codex.models = func(w http.ResponseWriter) { io.WriteString(w, testModels) }
	w := httptest.NewRecorder()
	g.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "http://astra.local/v1/messages", strings.NewReader(plainRequest)))
	wantFailure(t, w, 400, "invalid_request_error", loginExpiredMessage)
	posts := codex.posts()
	if len(posts) != 2 || posts[1].Header.Get("Authorization") != "Bearer "+next["access_token"] {
		t.Fatal(len(posts))
	}
}

func TestUnlistedBackendHTTPStatusIsAPIError(t *testing.T) {
	env := newTestEnv(t, status(402, `{"error":{"code":"payment_required","message":"private text"}}`))
	wantFailure(t, env.post(t, "/v1/messages", plainRequest), 500, "api_error", "Astra backend request failed (http 402).")
}

func TestBackendRedirectIsAnError(t *testing.T) {
	env := newTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://example.invalid/", http.StatusTemporaryRedirect)
	})
	wantFailure(t, env.post(t, "/v1/messages", plainRequest), 500, "api_error", "Astra backend request failed (http 307).")
}

func TestNotSignedInIsBadRequest(t *testing.T) {
	env := newTestEnv(t)
	writeAuthFile(t, env.auth.path, `{"auth_mode":"apikey","OPENAI_API_KEY":"sk-x"}`)
	wantFailure(t, env.post(t, "/v1/messages", plainRequest), 400, "invalid_request_error", notSignedInMessage)
}

type streamClient struct {
	resp   *http.Response
	reader *bufio.Reader
}

func openStream(t *testing.T, server *httptest.Server, body string) *streamClient {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, server.URL+"/v1/messages", strings.NewReader(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return &streamClient{resp: resp, reader: bufio.NewReader(resp.Body)}
}

func (c *streamClient) next(t *testing.T) string {
	t.Helper()
	var name string
	for {
		line, err := c.reader.ReadString('\n')
		if err != nil {
			t.Fatalf("stream ended: %v", err)
		}
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "event: ") {
			name = strings.TrimPrefix(line, "event: ")
		}
		if strings.HasPrefix(line, "data: ") {
			return name
		}
	}
}

func heldStream(release <-chan struct{}, events ...string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		sse(events...)(w, r)
	}
}

func TestCommitAfterSixtySecondsWithoutContent(t *testing.T) {
	release := make(chan struct{})
	env := newTestEnv(t, heldStream(release, itemDone(0, backendMessage("m", "late")), completedEvent("")))
	server := httptest.NewServer(env.gateway)
	defer server.Close()
	go env.clock.fire(t, 60*time.Second)
	stream := openStream(t, server, plainRequest)
	if stream.resp.StatusCode != 200 || stream.next(t) != "message_start" {
		t.Fatal(stream.resp.StatusCode)
	}
	close(release)
	if stream.next(t) != "content_block_start" {
		t.Fatal("content after commit")
	}
}

func TestPingEveryFifteenSecondsAfterCommit(t *testing.T) {
	release := make(chan struct{})
	env := newTestEnv(t, heldStream(release))
	server := httptest.NewServer(env.gateway)
	defer server.Close()
	defer close(release)
	go env.clock.fire(t, 60*time.Second)
	stream := openStream(t, server, plainRequest)
	stream.next(t)
	stream.next(t)
	env.clock.fire(t, 15*time.Second)
	if name := stream.next(t); name != "ping" {
		t.Fatal(name)
	}
}

func TestErrorBeforeCommitIsHTTPStatus(t *testing.T) {
	release := make(chan struct{})
	env := newTestEnv(t, heldStream(release, `{"type":"response.failed","response":{"error":{"code":"context_length_exceeded"}}}`))
	server := httptest.NewServer(env.gateway)
	defer server.Close()
	close(release)
	stream := openStream(t, server, plainRequest)
	if stream.resp.StatusCode != 400 {
		t.Fatal(stream.resp.StatusCode)
	}
}

func TestToolOnlyResponseCommitsAtCompleted(t *testing.T) {
	env := newTestEnv(t, sse(itemDone(0, callItem("call_1", "Read", `{}`)), completedEvent("")))
	w := env.post(t, "/v1/messages", plainRequest)
	events := readEvents(t, w.Body.String())
	if w.Code != 200 || events[0].Name != "message_start" || events[1].Name != "content_block_start" {
		t.Fatal(w.Body.String())
	}
}

func goroutines() int {
	runtime.GC()
	return runtime.NumGoroutine()
}

func waitGoroutines(t *testing.T, want int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for goroutines() > want {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<20)
			t.Fatalf("goroutines %d > %d\n%s", runtime.NumGoroutine(), want, buf[:runtime.Stack(buf, true)])
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestClientDisconnectCancelsBackendWithinOneSecond(t *testing.T) {
	backendDone := make(chan time.Time, 1)
	started := make(chan struct{})
	env := newTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		sse(itemAdded(0, `{"id":"m","type":"message","role":"assistant","content":[]}`), textDelta(0, "m", "partial"))(w, r)
		close(started)
		<-r.Context().Done()
		backendDone <- time.Now()
	})
	server := httptest.NewServer(env.gateway)
	defer server.Close()
	server.Client().Get(server.URL + "/warm")
	before := goroutines()
	stream := openStream(t, server, plainRequest)
	stream.next(t)
	<-started
	closed := time.Now()
	stream.resp.Body.Close()
	select {
	case at := <-backendDone:
		if at.Sub(closed) > time.Second {
			t.Fatal("backend cancelled late")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("backend request not cancelled")
	}
	if len(env.codex.posts()) != 1 {
		t.Fatal("retried")
	}
	http.DefaultClient.CloseIdleConnections()
	server.CloseClientConnections()
	waitGoroutines(t, before)
}

type failingWriter struct {
	header http.Header
	writes int
}

func (f *failingWriter) Header() http.Header { return f.header }
func (f *failingWriter) WriteHeader(int)     {}
func (f *failingWriter) Flush()              {}
func (f *failingWriter) Write(p []byte) (int, error) {
	f.writes++
	if f.writes > 1 {
		return 0, io.ErrClosedPipe
	}
	return len(p), nil
}

func TestClientWriteFailureCancelsBackend(t *testing.T) {
	backendDone := make(chan struct{})
	env := newTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		sse(itemAdded(0, `{"id":"m","type":"message","role":"assistant","content":[]}`), textDelta(0, "m", "a"), textDelta(0, "m", "b"))(w, r)
		<-r.Context().Done()
		close(backendDone)
	})
	before := goroutines()
	r := httptest.NewRequest(http.MethodPost, "http://astra.local/v1/messages", strings.NewReader(plainRequest))
	done := make(chan struct{})
	writer := &failingWriter{header: http.Header{}}
	go func() {
		env.gateway.ServeHTTP(writer, r)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler kept running after write failure")
	}
	select {
	case <-backendDone:
	case <-time.After(time.Second):
		t.Fatal("backend not cancelled")
	}
	if len(env.codex.posts()) != 1 {
		t.Fatal("retried")
	}
	if writer.writes < 2 {
		t.Fatalf("handler stopped after %d writes, before the failing one", writer.writes)
	}
	waitGoroutines(t, before+2)
}

func TestParallelRequestsOnTwoCacheKeys(t *testing.T) {
	var responses []func(http.ResponseWriter, *http.Request)
	for i := 0; i < 8; i++ {
		responses = append(responses, okText)
	}
	env := newTestEnv(t, responses...)
	var wg sync.WaitGroup
	codes := make([]int, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := "s" + itoa(i%2)
			codes[i] = env.post(t, "/v1/messages", plainRequest, "x-astra-cache-key", key, "x-astra-loop-key", key).Code
		}(i)
	}
	wg.Wait()
	sessions := map[string]int{}
	for _, p := range env.codex.posts() {
		sessions[p.Header.Get("Session-Id")]++
	}
	if len(sessions) != 2 || sessions[uuidV5("s0")] != 4 || sessions[uuidV5("s1")] != 4 {
		t.Fatal(sessions, codes)
	}
	for _, code := range codes {
		if code != 200 {
			t.Fatal(codes)
		}
	}
}

func TestShutdownCancelsBackendRequest(t *testing.T) {
	backendDone := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	env := newTestEnv(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(backendDone)
	})
	r := httptest.NewRequest(http.MethodPost, "http://astra.local/v1/messages", strings.NewReader(plainRequest)).WithContext(ctx)
	go env.gateway.ServeHTTP(httptest.NewRecorder(), r)
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case <-backendDone:
	case <-time.After(time.Second):
		t.Fatal("not cancelled")
	}
}
