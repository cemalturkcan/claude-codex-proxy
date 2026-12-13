package main

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
)

func translated(t *testing.T, raw string) Turn {
	t.Helper()
	var req Request
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatal(err)
	}
	turn, err := translate(context.Background(), req, func(context.Context, string, string) ([]Object, error) { return nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	return turn
}

func TestConversationOrder(t *testing.T) {
	turn := translated(t, `{"messages":[{"role":"user","content":"first"},{"role":"assistant","content":[{"type":"thinking","thinking":"private","signature":"opaque"},{"type":"text","text":"answer"}]},{"role":"system","content":"reminder"},{"role":"user","content":"next"}]}`)
	expected := []Object{
		{"type": "message", "role": "user", "content": []Object{{"type": "input_text", "text": "first"}}},
		{"type": "message", "role": "assistant", "content": []Object{{"type": "output_text", "text": "answer"}}},
		{"type": "message", "role": "developer", "content": []Object{{"type": "input_text", "text": "reminder"}}},
	}
	if !reflect.DeepEqual(turn.History, expected) {
		t.Fatalf("history: %#v", turn.History)
	}
}

func TestToolPairs(t *testing.T) {
	turn := translated(t, `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"A","name":"Read","input":{"path":"x"}},{"type":"tool_use","id":"B","name":"Find","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"B","content":[{"type":"tool_reference","tool_name":"Find"}]},{"type":"tool_result","tool_use_id":"A","content":"missing","is_error":true}]}]}`)
	var ids []any
	for _, item := range turn.History {
		ids = append(ids, item["call_id"])
	}
	if !reflect.DeepEqual(ids, []any{"A", "B", "B", "A"}) {
		t.Fatalf("tool call order %v", ids)
	}
}

func TestImageInput(t *testing.T) {
	turn := translated(t, `{"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"YWJj"}}]}]}`)
	if !reflect.DeepEqual(turn.Input, []Object{{"type": "image", "url": "data:image/png;base64,YWJj"}}) {
		t.Fatal(turn.Input)
	}
}

func TestMediaFromMatchingToolOnly(t *testing.T) {
	var req Request
	if err := json.Unmarshal([]byte(`{"messages":[{"role":"assistant","content":[{"type":"tool_use","name":"mcp__astra-media__listen","id":"A","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"A","content":[{"type":"text","text":"marker"}]},{"type":"text","text":"marker"}]}]}`), &req); err != nil {
		t.Fatal(err)
	}
	var called []string
	turn, err := translate(context.Background(), req, func(_ context.Context, name, marker string) ([]Object, error) {
		called = append(called, name+" "+marker)
		return []Object{{"type": "audio", "url": "data:audio/mpeg;base64,YQ=="}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(called, []string{"mcp__astra-media__listen marker"}) || len(turn.Input) != 2 || turn.Input[0]["type"] != "audio" {
		t.Fatal(called, turn.Input)
	}
}

func TestEffort(t *testing.T) {
	turn := translated(t, `{"output_config":{"effort":"xhigh"},"messages":[{"role":"user","content":"x"}]}`)
	if turn.Effort != "xhigh" {
		t.Fatal(turn.Effort)
	}
}

func TestDeferredTools(t *testing.T) {
	turn := translated(t, `{"tools":[{"name":"mcp__astra-media__watch","description":"watch","defer_loading":true,"input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"x"}]}`)
	if !reflect.DeepEqual(turn.Tools, []Object{{"type": "function", "name": "mcp__astra-media__watch", "description": "watch", "inputSchema": Object{"type": "object"}}}) {
		t.Fatal(turn.Tools)
	}
}

func TestUnsupportedInput(t *testing.T) {
	_, err := translate(context.Background(), Request{Messages: []Message{{Role: "user", Content: json.RawMessage(`[{"type":"document"}]`)}}}, nil)
	if err == nil {
		t.Fatal("expected a document error")
	}
}

func TestAudioHistory(t *testing.T) {
	var req Request
	if err := json.Unmarshal([]byte(`{"messages":[{"role":"assistant","content":[{"type":"tool_use","name":"mcp__astra-media__listen","id":"A","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"A","content":"reference"}]},{"role":"assistant","content":"Ready."},{"role":"user","content":"What did you hear?"}]}`), &req); err != nil {
		t.Fatal(err)
	}
	turn, err := translate(context.Background(), req, func(context.Context, string, string) ([]Object, error) {
		return []Object{{"type": "audio", "url": "data:audio/mpeg;base64,YQ=="}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	expected := Object{"type": "message", "role": "user", "content": []Object{{"type": "input_audio", "audio_url": "data:audio/mpeg;base64,YQ=="}}}
	if !reflect.DeepEqual(turn.History[2], expected) {
		t.Fatal(turn.History)
	}
}
