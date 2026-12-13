package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type brokenWriter struct{ *httptest.ResponseRecorder }

func (w brokenWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func loopRequest(body string, headers ...string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "http://astra.local/v1/messages", strings.NewReader(body))
	r.Header.Set("x-astra-loop-key", loopKey)
	r.Header.Set("x-astra-cache-key", "sess")
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	return r
}

func (e *testGatewayEnv) postWhileReading(t *testing.T, body string, during func()) *httptest.ResponseRecorder {
	t.Helper()
	r := loopRequest(body)
	r.Body = io.NopCloser(&switchBody{Reader: r.Body, swap: during})
	w := httptest.NewRecorder()
	e.gateway.ServeHTTP(w, r)
	return w
}

func (e *testGatewayEnv) switchLoginWhileReading(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	return e.postWhileReading(t, body, func() { writeAuthFile(t, e.auth.path, newTestLogin(t).document()) })
}

func TestLoginSwitchedDuringUploadSendsNoBackendRequest(t *testing.T) {
	env := newTestEnv(t, okText)
	env.switchLoginWhileReading(t, plainRequest)
	if n := len(env.codex.posts()); n != 0 {
		t.Fatalf("%d backend requests", n)
	}
}

func TestLoginSwitchedDuringUploadIsAccountChanged(t *testing.T) {
	env := newTestEnv(t, okText)
	wantFailure(t, env.switchLoginWhileReading(t, plainRequest), 400, "invalid_request_error", accountChangedMessage)
}

func TestLoginSwitchedDuringUploadReadsNoModelList(t *testing.T) {
	env := newTestEnv(t, okText)
	env.switchLoginWhileReading(t, plainRequest)
	if n := len(env.codex.modelReads()); n != 0 {
		t.Fatalf("%d model list reads", n)
	}
}

func TestAccountHeaderNamesTheLoginPinnedAtArrival(t *testing.T) {
	env := newTestEnv(t, okText)
	if got := env.switchLoginWhileReading(t, plainRequest).Header().Get("x-astra-account"); got != env.account() {
		t.Fatalf("x-astra-account %q", got)
	}
}

func TestDetachedResultSurvivesAFailedDelivery(t *testing.T) {
	env := newTestEnv(t, okText, okText)
	env.gateway.ServeHTTP(brokenWriter{httptest.NewRecorder()}, loopRequest(detachedBody, "x-astra-detach", "1"))
	env.detach(detachedBody).finish(t)
	if n := len(env.codex.posts()); n != 1 {
		t.Fatalf("%d backend requests", n)
	}
}

func TestRememberedFailureSurvivesAFailedDelivery(t *testing.T) {
	env := newTestEnv(t, committedOverflow, okText)
	env.postLoop(t, engineStream)
	env.gateway.ServeHTTP(brokenWriter{httptest.NewRecorder()}, loopRequest(engineDuplicate))
	if got := env.postLoop(t, engineDuplicate); got.code != 400 {
		t.Fatalf("duplicate got %d", got.code)
	}
}

type flushHook struct {
	*httptest.ResponseRecorder
	onError func()
}

func (w flushHook) Flush() {
	w.ResponseRecorder.Flush()
	if strings.Contains(w.Body.String(), "event: error") {
		w.onError()
	}
}

func TestDuplicateSentWhileTheSSEErrorIsFlushedGetsTheSameVerdict(t *testing.T) {
	env := newTestEnv(t, committedOverflow, okText)
	var got *httpResult
	w := flushHook{httptest.NewRecorder(), func() {
		if got == nil {
			got = env.postLoop(t, engineDuplicate)
		}
	}}
	env.gateway.ServeHTTP(w, loopRequest(engineStream))
	if got == nil || got.code != 400 {
		t.Fatalf("duplicate got %+v", got)
	}
}

func TestFirstContentStartsTheDeltaTimer(t *testing.T) {
	env := newTestEnv(t)
	x := exchange{g: env.gateway, sink: &sseSink{w: httptest.NewRecorder()}}
	rs := newResponseStream(x.sink, "a", "m")
	if _, err := rs.handle(itemDone(0, backendMessage("m", "hello"))); err != nil {
		t.Fatal(err)
	}
	x.watchLiveness()
	env.clock.advance(55 * time.Second)
	rs.handle(`{"type":"response.in_progress"}`)
	x.watchLiveness()
	if got := env.clock.armedAt(t, deltaEvery); !got.Equal(testNow) {
		t.Fatalf("delta timer re-armed at %v by an event without content", got)
	}
}

func TestFirstContentStartsThePingTimer(t *testing.T) {
	env := newTestEnv(t)
	x := exchange{g: env.gateway, sink: &sseSink{w: httptest.NewRecorder()}}
	rs := newResponseStream(x.sink, "a", "m")
	if _, err := rs.handle(itemDone(0, backendMessage("m", "hello"))); err != nil {
		t.Fatal(err)
	}
	x.watchLiveness()
	env.clock.advance(10 * time.Second)
	rs.handle(`{"type":"response.in_progress"}`)
	x.watchLiveness()
	if got := env.clock.armedAt(t, pingEvery); !got.Equal(testNow) {
		t.Fatalf("ping timer re-armed at %v by an event that wrote nothing", got)
	}
}

func TestContentPostponesThePing(t *testing.T) {
	live := openLive(t, []string{messageAdded}, textDelta(0, "msg_1", "more"))
	live.waitForTextStart(t)
	live.env.clock.advance(10 * time.Second)
	close(live.release)
	wantSequence(t, live.stream.events(t, 1), textDeltaOut(0, "more"))
	if got := live.env.clock.armedGeneration(t, pingEvery, 2); !got.Equal(testNow.Add(10 * time.Second)) {
		t.Fatalf("ping timer re-armed at %v", got)
	}
}

func TestCaseVariantStreamKeyDoesNotDecideStreaming(t *testing.T) {
	env := newTestEnv(t, okText)
	got := env.postLoop(t, `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}],"stream":false,"Stream":true}`)
	if ct := got.header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content type %q", ct)
	}
}

func countTokens(t *testing.T, env *testGatewayEnv, body string) string {
	t.Helper()
	return strings.TrimSpace(env.post(t, "/v1/messages/count_tokens", body).Body.String())
}

func TestEstimateIgnoresPadding(t *testing.T) {
	env := newTestEnv(t)
	if a, b := countTokens(t, env, plainRequest), countTokens(t, env, plainRequest+strings.Repeat(" ", 200)); a != b {
		t.Fatalf("%s vs %s", a, b)
	}
}

func TestEstimateIgnoresIgnoredFields(t *testing.T) {
	env := newTestEnv(t)
	padded := strings.Replace(plainRequest, `"stream":true`, `"stream":true,"metadata":{"user_id":"`+strings.Repeat("x", 400)+`"}`, 1)
	if a, b := countTokens(t, env, plainRequest), countTokens(t, env, padded); a != b {
		t.Fatalf("%s vs %s", a, b)
	}
}

func TestEstimateSkipsCarrierSignatures(t *testing.T) {
	env := newTestEnv(t)
	request := func(sig string) string {
		return `{"model":"gpt-6.3-astra","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"` + sig + `"}]},{"role":"user","content":"hi"}]}`
	}
	long := carrierSignature(env.account(), "gpt-6.3-astra", json.RawMessage(reasoningItem("rs_1", strings.Repeat("s", 4000))))
	if a, b := countTokens(t, env, request("")), countTokens(t, env, request(long)); a != b {
		t.Fatalf("%s vs %s", a, b)
	}
}

func TestEstimateCountsText(t *testing.T) {
	env := newTestEnv(t)
	body := `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"` + strings.Repeat("a", 400) + `"}]}`
	if got := countTokens(t, env, body); got != `{"input_tokens":100}` {
		t.Fatal(got)
	}
}

func TestEstimateCountsToolJSON(t *testing.T) {
	env := newTestEnv(t)
	body := `{"model":"gpt-6.3-astra","tools":[{"name":"Read","description":"","input_schema":{"p":"` + strings.Repeat("a", 388) + `"}}],"messages":[]}`
	if got := countTokens(t, env, body); got != `{"input_tokens":100}` {
		t.Fatal(got)
	}
}

func TestShutdownReleasesAKeptDetachedResult(t *testing.T) {
	gate := newBackendGate(t)
	env := newTestEnv(t, gate.then(okText))
	ctx, cancel := context.WithCancel(t.Context())
	env.gateway.ctx = ctx
	abandonedDetached(t, gate, env)
	gate.open()
	env.clock.armed(t, keepDetached)
	cancel()
	env.flightsSettled(t)
}

func TestAccountHeaderOnThreadNotFound(t *testing.T) {
	env := newTestEnv(t)
	w := env.post(t, "/v1/messages", `{"model":"gpt-6.3-astra","thread":{"type":"continue","previous_message_id":"m"},"messages":[]}`)
	if got := w.Header().Get("x-astra-account"); got != env.account() {
		t.Fatalf("x-astra-account %q", got)
	}
}

func TestAccountHeaderOnUnknownRoute(t *testing.T) {
	env := newTestEnv(t)
	if got := env.post(t, "/v1/other", `{}`).Header().Get("x-astra-account"); got != env.account() {
		t.Fatalf("x-astra-account %q", got)
	}
}

func TestAccountHeaderOnInvalidBody(t *testing.T) {
	env := newTestEnv(t)
	if got := env.post(t, "/v1/messages", `{`).Header().Get("x-astra-account"); got != env.account() {
		t.Fatalf("x-astra-account %q", got)
	}
}

func heldOpen(release <-chan struct{}, next func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
			next(w, r)
		case <-r.Context().Done():
		}
	}
}

func headersWithin(t *testing.T, server *httptest.Server, body string) *http.Response {
	t.Helper()
	got := make(chan *http.Response, 1)
	go func() {
		req, _ := http.NewRequest(http.MethodPost, server.URL+"/v1/messages", strings.NewReader(body))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			got <- nil
			return
		}
		got <- resp
	}()
	select {
	case resp := <-got:
		if resp == nil {
			t.Fatal("request failed")
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	case <-time.After(2 * time.Second):
		t.Fatal("no response headers")
	}
	return nil
}

func heldServer(t *testing.T, env *testGatewayEnv, release chan struct{}) *httptest.Server {
	server := httptest.NewServer(env.gateway)
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	return server
}

func TestCommitTimerIsServedWhileTheBackendHoldsHeaders(t *testing.T) {
	release := make(chan struct{})
	env := newTestEnv(t, heldOpen(release, okText))
	server := heldServer(t, env, release)
	go env.clock.fire(t, commitAfter)
	if resp := headersWithin(t, server, plainRequest); resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
}

func TestCommitTimerIsServedWhileTheModelListIsRead(t *testing.T) {
	release := make(chan struct{})
	env := newTestEnv(t, okText)
	env.codex.models = func(w http.ResponseWriter) {
		<-release
		io.WriteString(w, testModels)
	}
	server := heldServer(t, env, release)
	go env.clock.fire(t, commitAfter)
	if resp := headersWithin(t, server, plainRequest); resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
}

func TestPingIsServedWhileAContinuationWaitsForHeaders(t *testing.T) {
	release := make(chan struct{})
	env := newTestEnv(t, continuation("one", 100), heldOpen(release, okText))
	server := heldServer(t, env, release)
	stream := openStream(t, server, plainRequest)
	for range 8 {
		stream.next(t)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(env.codex.posts()) < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	env.clock.fire(t, pingEvery)
	if name := stream.event(t); name != `ping {"type":"ping"}` {
		t.Fatal(name)
	}
}

func TestUsageNeverReportsNegativeInput(t *testing.T) {
	_, body := streamOf(t, itemDone(0, backendMessage("msg_1", "ok")),
		completedEvent(`{"input_tokens":100,"input_tokens_details":{"cached_tokens":90,"cache_write_tokens":20},"output_tokens":5}`))
	if !strings.Contains(body, `"usage":{"input_tokens":0,"output_tokens":5,"cache_read_input_tokens":90,"cache_creation_input_tokens":20}`) {
		t.Fatal(body)
	}
}

func TestBodyOver256MiBIsOverflow(t *testing.T) {
	env := newTestEnv(t)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.Write([]byte(`{"model":"gpt-6.3-astra","messages":[]}`))
	pad := bytes.Repeat([]byte(" "), 1<<20)
	for range 257 {
		zw.Write(pad)
	}
	zw.Close()
	w := env.post(t, "/v1/messages", buf.String(), "Content-Encoding", "gzip")
	wantFailure(t, w, 400, "invalid_request_error", "prompt is too long: 869820 tokens > 828400 maximum")
}

func TestNothingIsWrittenAfterTheClientLeft(t *testing.T) {
	gate := newBackendGate(t)
	env := newTestEnv(t, gate.then(okText))
	p := env.start(plainRequest)
	gate.wait(t, gate.arrived, "backend request")
	p.cancel()
	if body := p.finish(t).Body.String(); body != "" {
		t.Fatalf("written after the client left: %q", body)
	}
}

type failedFlush struct{ *httptest.ResponseRecorder }

func (w failedFlush) FlushError() error { return io.ErrClosedPipe }

type gatedFlush struct {
	*httptest.ResponseRecorder
	once             sync.Once
	started, release chan struct{}
	err              error
}

func newGatedFlush(err error) *gatedFlush {
	return &gatedFlush{ResponseRecorder: httptest.NewRecorder(), started: make(chan struct{}), release: make(chan struct{}), err: err}
}

func (w *gatedFlush) FlushError() error {
	w.once.Do(func() { close(w.started) })
	<-w.release
	return w.err
}

type reservationWait struct {
	context.Context
	once    sync.Once
	entered chan struct{}
}

func (c *reservationWait) Done() <-chan struct{} {
	c.once.Do(func() { close(c.entered) })
	return c.Context.Done()
}

func (e *testGatewayEnv) waitingDelivery(t *testing.T, body string, headers ...string) *pending {
	t.Helper()
	ctx := &reservationWait{Context: context.Background(), entered: make(chan struct{})}
	second := e.serve(loopRequest(body, headers...).WithContext(ctx))
	select {
	case <-ctx.entered:
	case <-second.done:
		t.Error("second delivery bypassed the reservation")
	case <-time.After(3 * time.Second):
		t.Error("second delivery did not wait for the reservation")
	}
	return second
}

func (e *testGatewayEnv) competingDelivery(t *testing.T, flushErr error, body string, headers ...string) *httptest.ResponseRecorder {
	t.Helper()
	first := newGatedFlush(flushErr)
	done := make(chan struct{})
	go func() {
		e.gateway.ServeHTTP(first, loopRequest(body, headers...))
		close(done)
	}()
	select {
	case <-first.started:
	case <-time.After(3 * time.Second):
		close(first.release)
		t.Fatal("delivery did not reach its flush")
	}
	second := e.waitingDelivery(t, body, headers...)
	close(first.release)
	<-done
	w := second.finish(t)
	servedSeparately(t, first.ResponseRecorder, w)
	return w
}

func servedSeparately(t *testing.T, a, b *httptest.ResponseRecorder) {
	t.Helper()
	if first, second := a.Header().Get("request-id"), b.Header().Get("request-id"); first == "" || second == "" || first == second {
		t.Errorf("request ids %q and %q", first, second)
	}
}

var freshText = sse(itemDone(0, backendMessage("msg_1", "fresh")), completedEvent(""))

func TestRememberedFailureIsReservedByOneLaterRequest(t *testing.T) {
	env := newTestEnv(t, committedOverflow, okText)
	env.postLoop(t, engineStream)
	if w := env.competingDelivery(t, nil, engineDuplicate); w.Code != 200 {
		t.Fatalf("second duplicate got %d", w.Code)
	}
}

func TestRememberedFailureGoesToTheWaitingRequestWhenAFlushFails(t *testing.T) {
	env := newTestEnv(t, committedOverflow)
	env.postLoop(t, engineStream)
	if w := env.competingDelivery(t, io.ErrClosedPipe, engineDuplicate); w.Code != 400 {
		t.Fatalf("second duplicate got %d", w.Code)
	}
}

func TestRememberedFailureSurvivesAFailedFlush(t *testing.T) {
	env := newTestEnv(t, committedOverflow)
	env.postLoop(t, engineStream)
	env.gateway.ServeHTTP(failedFlush{httptest.NewRecorder()}, loopRequest(engineDuplicate))
	if got := env.postLoop(t, engineDuplicate); got.code != 400 {
		t.Fatalf("duplicate got %d", got.code)
	}
}

func TestKeptDetachedResultIsReservedByOneLaterRequest(t *testing.T) {
	env := newTestEnv(t, okText, freshText)
	env.gateway.ServeHTTP(brokenWriter{httptest.NewRecorder()}, loopRequest(detachedBody, "x-astra-detach", "1"))
	if body := env.competingDelivery(t, nil, detachedBody, "x-astra-detach", "1").Body.String(); !strings.Contains(body, `"text":"fresh"`) {
		t.Fatalf("second request got %s", body)
	}
}

func TestKeptDetachedResultGoesToTheWaitingRequestWhenAFlushFails(t *testing.T) {
	env := newTestEnv(t, okText, freshText)
	env.gateway.ServeHTTP(brokenWriter{httptest.NewRecorder()}, loopRequest(detachedBody, "x-astra-detach", "1"))
	w := env.competingDelivery(t, io.ErrClosedPipe, detachedBody, "x-astra-detach", "1")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"text":"ok"`) {
		t.Fatalf("second request got %d %s", w.Code, w.Body.String())
	}
	if n := len(env.codex.posts()); n != 1 {
		t.Fatalf("%d backend requests", n)
	}
}

func TestKeptDetachedResultSurvivesAFailedFlush(t *testing.T) {
	env := newTestEnv(t, okText, okText)
	env.gateway.ServeHTTP(brokenWriter{httptest.NewRecorder()}, loopRequest(detachedBody, "x-astra-detach", "1"))
	env.gateway.ServeHTTP(failedFlush{httptest.NewRecorder()}, loopRequest(detachedBody, "x-astra-detach", "1"))
	env.detach(detachedBody).finish(t)
	if n := len(env.codex.posts()); n != 1 {
		t.Fatalf("%d backend requests", n)
	}
}

func TestExpiredRememberedFailureIsSweptByOtherTraffic(t *testing.T) {
	env := newTestEnv(t, committedOverflow, okText)
	env.postLoop(t, engineStream)
	env.clock.advance(recallFor)
	env.post(t, "/v1/messages", plainRequest)
	env.gateway.mu.Lock()
	defer env.gateway.mu.Unlock()
	if n := len(env.gateway.recalls); n != 0 {
		t.Fatalf("%d remembered failures kept", n)
	}
}

func TestShutdownClearsRememberedFailures(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	g := NewGateway(ctx, nil, nil, nil)
	g.remember(requestKey{}, failureReply{APIError: errContradiction})
	cancel()
	deadline := time.Now().Add(3 * time.Second)
	for {
		g.mu.Lock()
		n := len(g.recalls)
		g.mu.Unlock()
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d remembered failures kept after shutdown", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestCommitDeadlineCountsFromArrival(t *testing.T) {
	release := make(chan struct{})
	env := newTestEnv(t, heldOpen(release, okText))
	t.Cleanup(func() { close(release) })
	go env.postWhileReading(t, plainRequest, func() { env.clock.advance(55 * time.Second) })
	env.clock.armed(t, commitAfter-55*time.Second)
}

func TestCommitIsDueAtOnceWhenTheUploadTookLongerThanTheDeadline(t *testing.T) {
	release := make(chan struct{})
	env := newTestEnv(t, heldOpen(release, okText))
	t.Cleanup(func() { close(release) })
	go env.postWhileReading(t, plainRequest, func() { env.clock.advance(commitAfter + 10*time.Second) })
	env.clock.armed(t, 0)
}

type closeRecorder struct {
	io.Reader
	closed chan struct{}
}

func (b *closeRecorder) Close() error {
	close(b.closed)
	return nil
}

type openAfterCancel struct {
	opened chan struct{}
	body   *closeRecorder
}

func (o *openAfterCancel) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.HasSuffix(r.URL.Path, "/responses") {
		return http.DefaultTransport.RoundTrip(r)
	}
	close(o.opened)
	<-r.Context().Done()
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: o.body, Request: r}, nil
}

func TestStreamOpenedWhileATimerWriteFailedIsClosed(t *testing.T) {
	env := newTestEnv(t)
	transport := &openAfterCancel{opened: make(chan struct{}), body: &closeRecorder{Reader: strings.NewReader(""), closed: make(chan struct{})}}
	env.gateway.backend = NewBackend(context.Background(), env.auth.store, &http.Client{Transport: transport}, env.codex.URL)
	r := httptest.NewRequest(http.MethodPost, "http://astra.local/v1/messages", strings.NewReader(plainRequest))
	done := make(chan struct{})
	go func() {
		env.gateway.ServeHTTP(&failingWriter{header: http.Header{}}, r)
		close(done)
	}()
	<-transport.opened
	env.clock.fire(t, commitAfter)
	<-done
	select {
	case <-transport.body.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("the opened stream was left open")
	}
}
