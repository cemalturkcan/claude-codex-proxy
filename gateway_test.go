package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"
)

func gatewayRequest(method, path, body string) *http.Request {
	r := httptest.NewRequest(method, "http://127.0.0.1:8181"+path, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:55667"
	return r
}

func testGateway(t *testing.T, upstream http.Handler, gen Generate) http.Handler {
	t.Helper()
	if upstream == nil {
		upstream = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("unexpected forwarding")
			w.WriteHeader(http.StatusTeapot)
		})
	}
	server := httptest.NewServer(upstream)
	t.Cleanup(server.Close)
	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return gateway(u, func(ctx context.Context, r Request) (Turn, error) { return Turn{Instructions: r.Model}, nil }, gen)
}

func TestGatewayForwardsClaudeMessagesIntact(t *testing.T) {
	const body = " { \"model\":\"claude-opus-5-5\", \"unrecognized\": true }\n"
	const path = "/v1/messages?beta=true"
	h := testGateway(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil || string(b) != body || r.RequestURI != path || r.Header.Get("anthropic-beta") != "example" {
			t.Error("upstream received a changed request")
		}
		w.Header().Set("Request-Id", "upstream-id")
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, "busy")
	}), nil)
	r := gatewayRequest("POST", path, body)
	r.Header.Set("anthropic-beta", "example")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 429 || w.Body.String() != "busy" || w.Header().Get("Request-Id") != "upstream-id" {
		t.Fatal("upstream response was changed")
	}
}

func TestGatewayForwardsOtherClaudePaths(t *testing.T) {
	h := testGateway(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, r.RequestURI) }), nil)
	for _, path := range []string{"/v1/models/claude-opus-5-5", "/v1/files?limit=1"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, gatewayRequest("GET", path, ""))
		if w.Body.String() != path {
			t.Errorf("path %s did not reach upstream", path)
		}
	}
}

func TestGatewayRejectsNonLocalRequests(t *testing.T) {
	h := testGateway(t, nil, nil)
	for name, change := range map[string]func(*http.Request){
		"browser": func(r *http.Request) { r.Header.Set("Origin", "null") },
		"remote":  func(r *http.Request) { r.RemoteAddr = "192.0.2.1:2345" },
		"host":    func(r *http.Request) { r.Host = "example.org:8181" },
	} {
		t.Run(name, func(t *testing.T) {
			r := gatewayRequest("GET", "/v1/models", "")
			change(r)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != 403 {
				t.Fatalf("got %d", w.Code)
			}
		})
	}
}

func TestGatewayListsAstra(t *testing.T) {
	h := testGateway(t, nil, nil)
	for _, path := range []string{"/v1/models?limit=1000", "/v1/models/" + astra} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, gatewayRequest("GET", path, ""))
		var model struct {
			ID   string
			Data []struct{ ID string }
		}
		if err := json.Unmarshal(w.Body.Bytes(), &model); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(path, "?") {
			if len(model.Data) != 1 {
				t.Fatal("expected one model")
			}
			model.ID = model.Data[0].ID
		}
		if model.ID != astra {
			t.Errorf("model = %q", model.ID)
		}
	}
}

func TestGatewayRejectsUnknownModel(t *testing.T) {
	h := testGateway(t, nil, nil)
	for _, path := range []string{"/v1/messages", "/v1/messages/", "/v1/messages/count_tokens"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, gatewayRequest("POST", path, `{"model":"gpt-unknown"}`))
		if w.Code != 404 {
			t.Errorf("%s got %d", path, w.Code)
		}
	}
}

func TestGatewayCountTokens(t *testing.T) {
	h := testGateway(t, nil, nil)
	w := httptest.NewRecorder()
	body := `{"model":"` + astra + `","messages":[{"role":"user","content":"test"}]}`
	h.ServeHTTP(w, gatewayRequest("POST", "/v1/messages/count_tokens", body))
	var count struct {
		Input int `json:"input_tokens"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &count); err != nil {
		t.Fatal(err)
	}
	if count.Input != (len(body)+3)/4 {
		t.Fatalf("got %d", count.Input)
	}
}

func runAstra(t *testing.T, stream bool, events []Event, final error) *httptest.ResponseRecorder {
	t.Helper()
	h := testGateway(t, nil, func(ctx context.Context, turn Turn, emit func(Event) error) error {
		if turn.Instructions != astra {
			t.Fatal("wrong translated turn")
		}
		for _, e := range events {
			if err := emit(e); err != nil {
				return err
			}
		}
		return final
	})
	body, err := json.Marshal(Object{"model": astra, "messages": []Object{{"role": "user", "content": "hi"}}, "stream": stream})
	if err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, gatewayRequest("POST", "/v1/messages", string(body)))
	return w
}

func gatewayEvents() []Event {
	return []Event{{Text: "I "}, {Text: "will check."}, {ToolID: "call_1", ToolName: "list", Arguments: json.RawMessage(`{"path":"a"}`)}, {InputTokens: 8, OutputTokens: 2}, {InputTokens: 8, OutputTokens: 6}}
}

func TestGatewayMessage(t *testing.T) {
	w := runAstra(t, false, gatewayEvents(), nil)
	var msg Object
	if err := json.Unmarshal(w.Body.Bytes(), &msg); err != nil {
		t.Fatal(err)
	}
	want := []any{Object{"type": "text", "text": "I will check."}, Object{"type": "tool_use", "id": "call_1", "name": "list", "input": Object{"path": "a"}}}
	if !reflect.DeepEqual(msg["content"], want) || msg["stop_reason"] != "tool_use" {
		t.Fatalf("unexpected message %v", msg)
	}
}

func readGatewayStream(t *testing.T, w *httptest.ResponseRecorder) []Object {
	t.Helper()
	if !w.Flushed || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatal("expected flushed event stream")
	}
	var events []Object
	for _, raw := range strings.Split(strings.TrimSuffix(w.Body.String(), "\n\n"), "\n\n") {
		name, data, ok := strings.Cut(raw, "\ndata: ")
		var event Object
		if !ok || json.Unmarshal([]byte(data), &event) != nil || "event: "+event["type"].(string) != name {
			t.Fatalf("bad event %q", raw)
		}
		events = append(events, event)
	}
	return events
}

func TestGatewayStream(t *testing.T) {
	events := readGatewayStream(t, runAstra(t, true, gatewayEvents(), nil))
	var types []string
	for _, e := range events {
		types = append(types, e["type"].(string))
	}
	want := []string{"message_start", "content_block_start", "content_block_delta", "content_block_delta", "content_block_stop", "content_block_start", "content_block_delta", "content_block_stop", "message_delta", "message_stop"}
	if !reflect.DeepEqual(types, want) {
		t.Fatalf("got %v", types)
	}
	if events[5]["index"] != float64(1) || events[6]["delta"].(Object)["partial_json"] != `{"path":"a"}` || events[8]["delta"].(Object)["stop_reason"] != "tool_use" {
		t.Fatal("bad tool stream")
	}
}

func TestGatewayStreamUsage(t *testing.T) {
	events := readGatewayStream(t, runAstra(t, true, gatewayEvents(), nil))
	usage := events[len(events)-2]["usage"]
	if !reflect.DeepEqual(usage, Object{"input_tokens": float64(8), "output_tokens": float64(6)}) {
		t.Fatalf("usage = %v", usage)
	}
}

func TestGatewayRateLimitBeforeStream(t *testing.T) {
	w := runAstra(t, true, nil, &APIError{429, "rate_limit_error", "too many requests"})
	if w.Code != 429 || !strings.Contains(w.Body.String(), "rate_limit_error") {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
}

func TestGatewayFailureDuringStream(t *testing.T) {
	events := readGatewayStream(t, runAstra(t, true, []Event{{Text: "hello"}}, &APIError{529, "overloaded_error", "busy"}))
	if events[len(events)-1]["type"] != "error" {
		t.Fatalf("missing stream error")
	}
}

func TestGatewayModelTimestamp(t *testing.T) {
	h := testGateway(t, nil, nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, gatewayRequest("GET", "/v1/models/"+astra, ""))
	var model struct {
		Created *time.Time `json:"created_at"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &model); err != nil || model.Created == nil {
		t.Fatal("expected an RFC 3339 timestamp")
	}
}

func TestGatewayInvalidFirstTool(t *testing.T) {
	w := runAstra(t, true, []Event{{ToolID: "call_1", ToolName: "list", Arguments: json.RawMessage("[]")}}, nil)
	if w.Code != 502 {
		t.Fatalf("got %d", w.Code)
	}
}

func TestGatewayStreamingOverHTTP(t *testing.T) {
	ready := make(chan struct{})
	srv := httptest.NewServer(testGateway(t, nil, func(ctx context.Context, t Turn, emit func(Event) error) error {
		if err := emit(Event{Text: "first"}); err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ready:
			return emit(Event{Text: "second"})
		}
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", srv.URL+"/v1/messages", strings.NewReader(`{"model":"`+astra+`","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	scanner := bufio.NewScanner(res.Body)
	var first, second, done bool
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.Contains(line, `"text":"first"`):
			first = true
			close(ready)
		case strings.Contains(line, `"text":"second"`):
			second = true
		case strings.Contains(line, `"stop_reason":"end_turn"`):
			done = true
		}
	}
	if scanner.Err() != nil || !first || !second || !done {
		t.Fatalf("stream did not complete: %v", scanner.Err())
	}
}

func TestStreamSendsHeartbeatDuringGeneration(t *testing.T) {
	ticks := make(chan time.Time)
	gen := func(ctx context.Context, turn Turn, emit func(Event) error) error {
		select {
		case ticks <- time.Now():
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
			return nil
		}
		return emit(Event{Text: "ok"})
	}
	w := httptest.NewRecorder()
	response := gatewayResponse{w: w, stream: true, content: []Object{}}
	if err := response.generate(t.Context(), gen, Turn{}, ticks); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.Body.String(), "event: ping\n") {
		t.Fatal(w.Body.String())
	}
}

func TestImageEncodingDoesNotInflateTokenEstimate(t *testing.T) {
	h := testGateway(t, nil, nil)
	count := func(data string) int {
		body := `{"model":"` + astra + `","messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + data + `"}}]}]}`
		w := httptest.NewRecorder()
		h.ServeHTTP(w, gatewayRequest("POST", "/v1/messages/count_tokens", body))
		var response struct {
			Input int `json:"input_tokens"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		return response.Input
	}
	const png = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
	if count(png) != count(png+strings.Repeat("AAAA", 10000)) {
		t.Fatal("encoding bytes counted as text")
	}
}

func TestToolUsageBeforeCodexTotals(t *testing.T) {
	w := runAstra(t, false, []Event{{ToolName: "Read", ToolID: "call", Arguments: json.RawMessage(`{"path":"file"}`)}}, nil)
	var response struct {
		Usage struct {
			Input  int `json:"input_tokens"`
			Output int `json:"output_tokens"`
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if response.Usage.Input <= 0 || response.Usage.Output <= 0 {
		t.Fatal(response.Usage)
	}
}

func TestToolUsageIncludesPrecedingText(t *testing.T) {
	w := runAstra(t, false, []Event{{Text: "Four plus four."}, {ToolName: "Read", ToolID: "test", Arguments: json.RawMessage(`{}`)}}, nil)
	var msg struct {
		Usage struct {
			Output int `json:"output_tokens"`
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &msg); err != nil {
		t.Fatal(err)
	}
	if msg.Usage.Output != 6 {
		t.Fatalf("got %d estimated output tokens", msg.Usage.Output)
	}
}
