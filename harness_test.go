package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const testModels = `{"models":[{"slug":"gpt-6.3-astra","use_responses_lite":true,"supports_reasoning_summary_parameter":true,"support_verbosity":true,"default_verbosity":"low"},{"slug":"gpt-classic"}]}`

type codexRequest struct {
	Method string
	Path   string
	Query  string
	Header http.Header
	Body   []byte
	Ctx    context.Context
}

type fakeCodex struct {
	*httptest.Server
	mu        sync.Mutex
	requests  []codexRequest
	models    func(w http.ResponseWriter)
	responses []func(w http.ResponseWriter, r *http.Request)
}

func newFakeCodex(t *testing.T, responses ...func(w http.ResponseWriter, r *http.Request)) *fakeCodex {
	f := &fakeCodex{responses: responses, models: func(w http.ResponseWriter) { io.WriteString(w, testModels) }}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.requests = append(f.requests, codexRequest{r.Method, r.URL.Path, r.URL.RawQuery, r.Header.Clone(), body, r.Context()})
		n := len(f.responsesSeen())
		models := f.models
		f.mu.Unlock()
		switch r.URL.Path {
		case "/models":
			models(w)
		case "/responses":
			if n > len(f.responses) {
				t.Errorf("unexpected backend request %d", n)
				w.WriteHeader(599)
				return
			}
			f.responses[n-1](w, r)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeCodex) responsesSeen() []codexRequest {
	var out []codexRequest
	for _, r := range f.requests {
		if r.Path == "/responses" {
			out = append(out, r)
		}
	}
	return out
}

func (f *fakeCodex) posts() []codexRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.responsesSeen()
}

func (f *fakeCodex) modelReads() []codexRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []codexRequest
	for _, r := range f.requests {
		if r.Path == "/models" {
			out = append(out, r)
		}
	}
	return out
}

func sse(events ...string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range events {
			var head struct{ Type string }
			json.Unmarshal([]byte(e), &head)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", head.Type, e)
			w.(http.Flusher).Flush()
		}
	}
}

func status(code int, body string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		io.WriteString(w, body)
	}
}

func itemAdded(index int, item string) string {
	return fmt.Sprintf(`{"type":"response.output_item.added","output_index":%d,"item":%s}`, index, item)
}

func itemDone(index int, item string) string {
	return fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":%s}`, index, item)
}

func textDelta(index int, id, delta string) string {
	return fmt.Sprintf(`{"type":"response.output_text.delta","output_index":%d,"item_id":%q,"content_index":0,"delta":%q}`, index, id, delta)
}

func summaryDone(id string, index int, text string) string {
	return fmt.Sprintf(`{"type":"response.reasoning_summary_text.done","item_id":%q,"output_index":0,"summary_index":%d,"text":%q}`, id, index, text)
}

func backendMessage(id, text string) string {
	return fmt.Sprintf(`{"id":%q,"type":"message","status":"completed","role":"assistant","phase":"final_answer","content":[{"type":"output_text","annotations":[],"text":%q}]}`, id, text)
}

func reasoningItem(id string, summaries ...string) string {
	parts := make([]string, len(summaries))
	for i, s := range summaries {
		parts[i] = fmt.Sprintf(`{"type":"summary_text","text":%q}`, s)
	}
	return fmt.Sprintf(`{"id":%q,"type":"reasoning","summary":[%s],"content":null,"encrypted_content":"enc-%s"}`, id, strings.Join(parts, ","), id)
}

func callItem(callID, name, args string) string {
	return fmt.Sprintf(`{"id":"fc_%s","type":"function_call","status":"completed","arguments":%q,"call_id":%q,"name":%q}`, callID, args, callID, name)
}

const usage1000 = `{"input_tokens":1000,"input_tokens_details":{"cached_tokens":600,"cache_write_tokens":100},"output_tokens":50,"output_tokens_details":{"reasoning_tokens":20},"total_tokens":1050}`

func completedEvent(usage string) string {
	if usage == "" {
		usage = usage1000
	}
	return `{"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":` + usage + `}}`
}

func endTurnFalse(usage string) string {
	return `{"type":"response.completed","response":{"id":"resp_1","status":"completed","end_turn":false,"usage":` + usage + `}}`
}

type fakeTimer struct {
	d       time.Duration
	at      time.Time
	c       chan time.Time
	stopped bool
}

type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
	added  chan struct{}
}

var testNow = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

func newFakeClock() *fakeClock { return &fakeClock{now: testNow, added: make(chan struct{}, 1024)} }

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeClock) advance(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(d)
	f.mu.Unlock()
}

func (f *fakeClock) After(d time.Duration) (<-chan time.Time, func()) {
	f.mu.Lock()
	timer := &fakeTimer{d: d, at: f.now, c: make(chan time.Time, 1)}
	f.timers = append(f.timers, timer)
	f.mu.Unlock()
	f.added <- struct{}{}
	return timer.c, func() {
		f.mu.Lock()
		timer.stopped = true
		f.mu.Unlock()
	}
}

func (f *fakeClock) armed(t *testing.T, d time.Duration) {
	t.Helper()
	f.armedAt(t, d)
}

func (f *fakeClock) armedAt(t *testing.T, d time.Duration) time.Time {
	t.Helper()
	return f.armedGeneration(t, d, 1)
}

func (f *fakeClock) activeTimerLocked(d time.Duration, generation int) *fakeTimer {
	var active *fakeTimer
	for _, timer := range f.timers {
		if timer.d != d {
			continue
		}
		generation--
		if !timer.stopped {
			active = timer
		}
	}
	if generation > 0 {
		return nil
	}
	return active
}

func (f *fakeClock) armedGeneration(t *testing.T, d time.Duration, generation int) time.Time {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		f.mu.Lock()
		timer := f.activeTimerLocked(d, generation)
		f.mu.Unlock()
		if timer != nil {
			return timer.at
		}
		select {
		case <-f.added:
		case <-deadline:
			t.Fatalf("no %v timer armed at generation %d", d, generation)
		}
	}
}

func (f *fakeClock) fire(t *testing.T, d time.Duration) {
	t.Helper()
	f.fireGeneration(t, d, 1)
}

func (f *fakeClock) fireGeneration(t *testing.T, d time.Duration, generation int) time.Time {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		f.mu.Lock()
		if timer := f.activeTimerLocked(d, generation); timer != nil {
			timer.stopped = true
			f.mu.Unlock()
			timer.c <- time.Time{}
			return timer.at
		}
		f.mu.Unlock()
		select {
		case <-f.added:
		case <-deadline:
			t.Errorf("no %v timer armed at generation %d", d, generation)
			return time.Time{}
		}
	}
}

type switchBody struct {
	io.Reader
	once sync.Once
	swap func()
}

func (b *switchBody) Read(p []byte) (int, error) {
	b.once.Do(b.swap)
	return b.Reader.Read(p)
}

type testGatewayEnv struct {
	gateway *Gateway
	codex   *fakeCodex
	auth    *authFixture
	login   testLogin
	clock   *fakeClock
}

func newTestEnv(t *testing.T, responses ...func(http.ResponseWriter, *http.Request)) *testGatewayEnv {
	t.Helper()
	login := newTestLogin(t)
	tokens := newTokenServer(t, func(w http.ResponseWriter, _ tokenRequest) {
		t.Error("unexpected token request")
		w.WriteHeader(500)
	})
	fx := newAuthFixture(t, login.document(), tokens.URL)
	codex := newFakeCodex(t, responses...)
	clock := newFakeClock()
	g := NewGateway(context.Background(), fx.store, NewBackend(context.Background(), fx.store, gatewayHTTPClient(), codex.URL), nil)
	g.clock = clock
	n := 0
	var mu sync.Mutex
	g.newID = func(prefix string) string {
		mu.Lock()
		defer mu.Unlock()
		n++
		return fmt.Sprintf("%sTEST%d", prefix, n)
	}
	return &testGatewayEnv{gateway: g, codex: codex, auth: fx, login: login, clock: clock}
}

func (e *testGatewayEnv) account() string {
	return Identity{e.login.AccountID, e.login.UserID, e.login.LoginOwner}.Hash()
}

func (e *testGatewayEnv) post(t *testing.T, path, body string, headers ...string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "http://astra.local"+path, strings.NewReader(body))
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	e.gateway.ServeHTTP(w, r)
	return w
}

func (e *testGatewayEnv) lastBody(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	posts := e.codex.posts()
	if len(posts) == 0 {
		t.Fatal("no backend request")
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(posts[len(posts)-1].Body, &body); err != nil {
		t.Fatal(err)
	}
	return body
}

type sentEvent struct{ Name, Data string }

func readEvents(t *testing.T, body string) []sentEvent {
	t.Helper()
	var events []sentEvent
	scanner := bufio.NewScanner(strings.NewReader(body))
	scanner.Buffer(nil, 1<<26)
	var name string
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			events = append(events, sentEvent{name, strings.TrimPrefix(line, "data: ")})
		}
	}
	return events
}

func eventLines(events []sentEvent) string {
	var b bytes.Buffer
	for _, e := range events {
		fmt.Fprintf(&b, "%s %s\n", e.Name, e.Data)
	}
	return b.String()
}

func wantEvents(t *testing.T, body string, want ...string) {
	t.Helper()
	got := eventLines(readEvents(t, body))
	expected := strings.Join(want, "\n") + "\n"
	if got != expected {
		t.Fatalf("events:\n%s\nwant:\n%s", got, expected)
	}
}

const (
	zeroUsage     = `{"input_tokens":0,"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}`
	usage300      = `{"input_tokens":300,"output_tokens":50,"cache_read_input_tokens":600,"cache_creation_input_tokens":100}`
	plainRequest  = `{"model":"gpt-6.3-astra","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	plainNoStream = `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}]}`
)

func messageStart(id string) string {
	return `message_start {"type":"message_start","message":{"id":"` + id + `","type":"message","role":"assistant","model":"gpt-6.3-astra","content":[],"stop_reason":null,"stop_sequence":null,"usage":` + zeroUsage + `}}`
}

func blockStart(index int, block string) string {
	return fmt.Sprintf(`content_block_start {"type":"content_block_start","index":%d,"content_block":%s}`, index, block)
}

func blockDelta(index int, delta string) string {
	return fmt.Sprintf(`content_block_delta {"type":"content_block_delta","index":%d,"delta":%s}`, index, delta)
}

func blockStop(index int) string {
	return fmt.Sprintf(`content_block_stop {"type":"content_block_stop","index":%d}`, index)
}

func messageDelta(stop, usage string) string {
	return `message_delta {"type":"message_delta","delta":{"stop_reason":"` + stop + `","stop_sequence":null},"usage":` + usage + `}`
}

const messageStop = `message_stop {"type":"message_stop"}`

func textStart(index int) string { return blockStart(index, `{"type":"text","text":""}`) }
func thinkingStart(index int) string {
	return blockStart(index, `{"type":"thinking","thinking":"","signature":""}`)
}
func textDeltaOut(index int, text string) string {
	return blockDelta(index, `{"type":"text_delta","text":`+string(encodeJSON(text))+`}`)
}
func thinkingDeltaOut(index int, text string) string {
	return blockDelta(index, `{"type":"thinking_delta","thinking":`+string(encodeJSON(text))+`}`)
}
func signatureOut(index int, sig string) string {
	return blockDelta(index, `{"type":"signature_delta","signature":"`+sig+`"}`)
}
