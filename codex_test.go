package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func fixtureTurn() Turn {
	return Turn{
		Instructions: "Use the supplied tools.",
		History:      []Object{{"type": "message", "role": "assistant", "content": "previous"}},
		Input:        []Object{{"type": "text", "text": "next"}, {"type": "audio", "url": "data:audio/wav;base64,AA=="}, {"type": "image", "url": "data:image/png;base64,AA=="}},
		Tools:        []Object{{"type": "function", "name": "Read", "description": "Read file", "inputSchema": Object{"type": "object"}}},
		Effort:       "high",
		OutputSchema: Object{"type": "object", "properties": Object{}},
	}
}

func TestCodexFixture(t *testing.T) {
	scenario := os.Getenv("CODEX_TEST_SCENARIO")
	if scenario == "" {
		return
	}
	defer os.Exit(0)
	args := os.Args[slices.Index(os.Args, "--")+1:]
	if slices.Equal(args, []string{"mcp", "list", "--json"}) {
		fmt.Print(`[{"name":"local-test","enabled":true},{"name":"disabled","enabled":false}]`)
		return
	}
	if slices.Contains(args, "mcp_servers.disabled.enabled=false") || !slices.Equal(args[:2], []string{"app-server", "--stdio"}) || !slices.Contains(args, "mcp_servers.local-test.enabled=false") {
		return
	}
	decoder := json.NewDecoder(os.Stdin)
	encoder := json.NewEncoder(os.Stdout)
	read := func(method string) Object {
		var request Object
		if decoder.Decode(&request) != nil || request["method"] != method {
			os.Exit(1)
		}
		return request
	}
	reply := func(req Object, result Object) {
		encoder.Encode(Object{"id": req["id"], "result": result})
	}
	notify := func(method string, params Object) { encoder.Encode(Object{"method": method, "params": params}) }
	init := read("initialize")
	if init["params"].(Object)["capabilities"].(Object)["experimentalApi"] != true {
		return
	}
	reply(init, Object{})
	read("initialized")
	thread := read("thread/start")
	p := thread["params"].(Object)
	cfg := p["config"].(Object)
	if p["model"] != astra || p["allowProviderModelFallback"] != false || p["ephemeral"] != true || p["sandbox"] != "read-only" || !reflect.DeepEqual(p["environments"], []any{}) || cfg["model_context_window"] != float64(872000) {
		return
	}
	if scenario == "reject" {
		encoder.Encode(Object{"id": thread["id"], "error": Object{"code": -32602, "message": "Invalid schema"}})
		return
	}
	model := astra
	if scenario == "fallback" {
		model = "another-model"
	}
	notify("thread/started", Object{})
	reply(thread, Object{"thread": Object{"id": "thread"}, "model": model})
	if scenario == "history" {
		want := fixtureTurn()
		history := read("thread/inject_items")
		replay := history["params"].(Object)
		same := func(value, want any) bool {
			a, _ := json.Marshal(value)
			b, _ := json.Marshal(want)
			return string(a) == string(b)
		}
		if p["baseInstructions"] != want.Instructions || !same(p["dynamicTools"], want.Tools) || replay["threadId"] != "thread" || !same(replay["items"], want.History) {
			return
		}
		reply(history, Object{})
		start := read("turn/start")
		input := start["params"].(Object)
		if input["threadId"] != "thread" || input["effort"] != want.Effort || !same(input["input"], want.Input) || !same(input["outputSchema"], want.OutputSchema) {
			return
		}
		reply(start, Object{})
	} else {
		reply(read("turn/start"), Object{})
	}
	switch scenario {
	case "stream":
		notify("error", Object{"willRetry": true, "error": Object{"message": "retrying"}})
		notify("item/agentMessage/delta", Object{"delta": "hel"})
		notify("item/agentMessage/delta", Object{"delta": "lo"})
		notify("thread/tokenUsage/updated", Object{"tokenUsage": Object{"total": Object{"inputTokens": 21, "outputTokens": 6}, "last": Object{"inputTokens": 11, "outputTokens": 4}}})
	case "tool":
		encoder.Encode(Object{"id": 9, "method": "item/tool/call", "params": Object{"callId": "call_1", "tool": "Read", "arguments": Object{"offset": 9007199254740993}}})
		decoder.Decode(new(any))
		return
	case "limit":
		notify("error", Object{"willRetry": false, "error": Object{"codexErrorInfo": "usageLimitExceeded", "message": "No credits"}})
		return
	case "http":
		notify("turn/completed", Object{"turn": Object{"status": "failed", "error": Object{"message": "Try again", "codexErrorInfo": Object{"responseTooManyFailedAttempts": Object{"httpStatusCode": 429}}}}})
		return
	case "cancel":
		notify("item/agentMessage/delta", Object{"delta": "started"})
		decoder.Decode(new(any))
		return
	case "broken":
		return
	}
	notify("turn/completed", Object{"turn": Object{"status": "completed"}})
}

func runFixture(ctx context.Context, scenario string, emit func(Event) error) error {
	turn := fixtureTurn()
	if scenario != "history" {
		turn.History = nil
	}
	return runCodex(ctx, turn, emit, func(ctx context.Context, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestCodexFixture$", "--"}, args...)...)
		cmd.Env = append(os.Environ(), "CODEX_TEST_SCENARIO="+scenario)
		return cmd
	})
}

func TestCodexReplaysHistoryBeforeStartingMultimodalTurn(t *testing.T) {
	if err := runFixture(t.Context(), "history", func(e Event) error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestCodexStreamsDeltasAndAbsoluteUsage(t *testing.T) {
	var events []Event
	err := runFixture(t.Context(), "stream", func(e Event) error { events = append(events, e); return nil })
	if err != nil {
		t.Fatal(err)
	}
	want := []Event{{Text: "hel"}, {Text: "lo"}, {InputTokens: 21, OutputTokens: 6}}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("got %+v", events)
	}
}

func TestCodexReturnsOnClaudeToolCall(t *testing.T) {
	var got []Event
	err := runFixture(t.Context(), "tool", func(e Event) error { got = append(got, e); return nil })
	if err != nil {
		t.Fatal(err)
	}
	want := []Event{{ToolID: "call_1", ToolName: "Read", Arguments: json.RawMessage(`{"offset":9007199254740993}`)}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
}

func TestCodexReturnsAPIErrors(t *testing.T) {
	for _, tt := range []struct {
		name          string
		status        int
		kind, message string
	}{
		{"limit", 429, "rate_limit_error", "No credits"},
		{"http", 429, "rate_limit_error", "Try again"},
		{"reject", 400, "invalid_request_error", "Invalid schema"},
		{"fallback", 502, "api_error", "model"},
		{"broken", 502, "api_error", "Codex"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			err := runFixture(t.Context(), tt.name, func(e Event) error { return nil })
			var api *APIError
			if !errors.As(err, &api) || api.Status != tt.status || api.Kind != tt.kind || !strings.Contains(api.Message, tt.message) {
				t.Fatalf("got %#v", err)
			}
		})
	}
}

func TestCodexStopsWhenRequestIsCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := runFixture(ctx, "cancel", func(Event) error { cancel(); return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

func TestCodexStopsWhenClientWriteFails(t *testing.T) {
	fail := errors.New("client disconnected")
	err := runFixture(t.Context(), "cancel", func(Event) error { return fail })
	if !errors.Is(err, fail) {
		t.Fatalf("got %v", err)
	}
}

func TestCodexContextOverflow(t *testing.T) {
	err := codexError{CodexErrorInfo: "contextWindowExceeded"}.apiError()
	if !strings.Contains(err.Error(), "capability_rejected: prompt_too_long") {
		t.Fatal(err)
	}
}
