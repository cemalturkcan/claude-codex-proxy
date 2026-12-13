package main

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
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
	if !reflect.DeepEqual(turn.Tools, []Object{{"type": "function", "name": "client_mcp__astra-media__watch", "description": "watch", "deferLoading": false, "inputSchema": Object{"type": "object"}}}) {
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

func TestReservedClientToolNames(t *testing.T) {
	turn := translated(t, `{"tools":[{"name":"mcp__astra-media__watch","input_schema":{"type":"object"}}],"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"test","name":"mcp__astra-media__watch","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"test","content":"unavailable","is_error":true}]}]}`)
	if turn.History[0]["name"] != "client_mcp__astra-media__watch" || turn.Tools[0]["name"] != turn.History[0]["name"] {
		t.Fatal(turn)
	}
}

func TestClaudeSearchHistory(t *testing.T) {
	turn := translated(t, `{"messages":[{"role":"assistant","content":[{"type":"server_tool_use","name":"web_search","id":"S","input":{}},{"type":"web_search_tool_result","tool_use_id":"S","content":[{"type":"web_search_result","url":"https://example.org","title":"Example","encrypted_content":"private"}]}]},{"role":"user","content":"next"}]}`)
	if turn.History[1]["output"] != "Example https://example.org" {
		t.Fatal(turn.History)
	}
}

func TestLateToolAddition(t *testing.T) {
	turn := translated(t, `{"messages":[{"role":"system","content":[{"type":"tool_addition","tool":{"name":"mcp__extra__read","input_schema":{"type":"object"}}}]},{"role":"user","content":"Use read"}]}`)
	if len(turn.Tools) != 1 || turn.Tools[0]["name"] != "client_mcp__extra__read" {
		t.Fatal(turn.Tools)
	}
}

func TestRemoteImageError(t *testing.T) {
	_, err := translate(t.Context(), Request{Messages: []Message{{Role: "user", Content: json.RawMessage(`[{"type":"image","source":{"type":"url","url":"https://example.com/file.png"}}]`)}}}, nil)
	if _, ok := err.(*APIError); !ok {
		t.Fatal(err)
	}
}

func TestMediaToolsAreImmediatelyAvailable(t *testing.T) {
	turn := translated(t, `{"tools":[{"name":"Bash","input_schema":{"type":"object"}},{"name":"mcp__astra-media__watch","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"Inspect the video"}]}`)
	if turn.Tools[0]["name"] != "client_mcp__astra-media__watch" || turn.Tools[0]["deferLoading"] != false {
		t.Fatal(turn.Tools)
	}
}

func TestREPLMedia(t *testing.T) {
	for _, test := range []struct {
		name, script string
		want         int
	}{
		{"called media", "self.log(await globalThis[\"mcp__astra-media__listen\"]({path:\"recording.mp3\"}))", 1},
		{"other code", "self.log(await Read({file_path:\"recording.txt\"}))", 0},
		{"different tool", "self.log(await globalThis[\"mcp__astra-media__watch\"]({path:\"movie.mp4\"}))", 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := mediaFixture(t, "voice.mp3", "-f", "lavfi", "-i", "sine=duration=0.5")
			marker, failed := mediaRequest(t, "listen", path)
			if failed {
				t.Fatal("listen failed")
			}
			req := replRequest(t, test.script, "<log>"+marker+"</log>")
			turn, err := translate(t.Context(), req, expandMedia)
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, part := range turn.Input {
				if part["type"] == "audio" {
					count++
				}
			}
			if count != test.want {
				t.Fatalf("got %d audio inputs", count)
			}
		})
	}
}

const listenREPL = `self.log(await globalThis["mcp__astra-media__listen"]({path:"recording.mp3"}))`
const watchREPL = `self.log(await globalThis['mcp__astra-media__watch']({path:"video.mp4"}))`

func replRequest(t *testing.T, code, logs string) Request {
	t.Helper()
	call, err := json.Marshal([]Object{{"type": "tool_use", "name": "REPL", "id": "call", "input": Object{"code": code}}})
	if err != nil {
		t.Fatal(err)
	}
	output, err := json.Marshal([]Object{{"type": "tool_result", "tool_use_id": "call", "content": "<repl-output>\n" + logs + "\n<result/>\n</repl-output>"}})
	if err != nil {
		t.Fatal(err)
	}
	return Request{Messages: []Message{{"assistant", call}, {"user", output}}}
}

func TestExpiredREPLMedia(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	for _, marker := range []string{mediaPrefix + strings.Repeat("0", 32), mediaPrefix + "incomplete"} {
		req := replRequest(t, listenREPL, "<log>"+marker+"</log>")
		_, err := translate(t.Context(), req, expandMedia)
		failure, ok := err.(*APIError)
		if !ok || failure.Status != 400 || !strings.Contains(failure.Message, "expired") || strings.Contains(failure.Message, marker) {
			t.Fatal("expected actionable expired media error")
		}
	}
}

func TestHistoricalREPLMedia(t *testing.T) {
	path := mediaFixture(t, "tone.mp3", "-f", "lavfi", "-i", "sine=duration=0.5")
	marker, failed := mediaRequest(t, "listen", path)
	if failed {
		t.Fatal("listen failed")
	}
	req := replRequest(t, listenREPL+";"+watchREPL, "<log>"+marker+"</log>\n<log>"+mediaPrefix+strings.Repeat("0", 32)+"</log>")
	req.Messages = append(req.Messages, Message{"assistant", json.RawMessage(`"Ready."`)}, Message{"user", json.RawMessage(`"Next."`)})
	turn, err := translate(t.Context(), req, expandMedia)
	if err != nil {
		t.Fatal(err)
	}
	text := turn.History[1]["output"].([]Object)[0]["text"].(string)
	if strings.Contains(text, mediaPrefix) || !strings.Contains(text, "Previous attachment unavailable.") || turn.History[2]["content"].([]Object)[0]["type"] != "input_audio" {
		t.Fatal("missing mixed historical attachments")
	}
}

func TestUnrelatedToolsCannotForwardMedia(t *testing.T) {
	path := mediaFixture(t, "tone.mp3", "-f", "lavfi", "-i", "sine=duration=0.5")
	marker, failed := mediaRequest(t, "listen", path)
	if failed {
		t.Fatal("listen failed")
	}
	for _, test := range []struct {
		name, code string
		failed     bool
	}{
		{"Read", "", false},
		{"REPL", `self.log(await Read({file_path:"mcp__astra-media__listen"}))`, false},
		{"REPL", "// " + listenREPL + "\nself.log(await Read({file_path:'text'}))", false},
		{"REPL", "self.log('" + listenREPL + "')", false},
		{"REPL", watchREPL, false},
		{"REPL", listenREPL, true},
	} {
		input, _ := json.Marshal(Object{"code": test.code})
		content, _ := json.Marshal("<repl-output><log>" + marker + "</log></repl-output>")
		output, media, err := toolResult(t.Context(), block{Content: content, IsError: test.failed}, block{Name: test.name, Input: input}, true, expandMedia)
		if err != nil || len(media) != 0 || strings.Contains(output[len(output)-1]["text"].(string), mediaPrefix) {
			t.Errorf("%s leaked or expanded an unrelated marker", test.name)
		}
	}
}

func TestMultipleREPLAttachments(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	audio, err := markMedia(t.Context(), "listen", mediaFixture(t, "tone.mp3", "-f", "lavfi", "-i", "sine=duration=0.5"))
	if err != nil {
		t.Fatal(err)
	}
	video, err := markMedia(t.Context(), "watch", mediaFixture(t, "video.mp4", "-f", "lavfi", "-i", "testsrc2=size=128x96:rate=10:duration=0.5", "-c:v", "mpeg4"))
	if err != nil {
		t.Fatal(err)
	}
	for _, logs := range []string{
		"<log>" + video + "</log>\n<log>" + audio + "</log>",
		"<log>" + video + "\n" + audio + "</log>",
		"<log>[\"" + video + "\",\"" + audio + "\"]</log>",
	} {
		req := replRequest(t, listenREPL+";"+watchREPL, logs)
		turn, err := translate(t.Context(), req, expandMedia)
		if err != nil {
			t.Fatal(err)
		}
		if len(turn.Input) < 3 || turn.Input[0]["type"] != "text" || turn.Input[1]["type"] != "image" || turn.Input[len(turn.Input)-1]["type"] != "audio" {
			t.Fatal("missing or reordered attachments")
		}
		if estimateTokens(req, 0) < 515 {
			t.Fatal("missing attachment token estimate")
		}
	}
}

func TestREPLAssignedMediaToolWithCaption(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	marker, err := markMedia(t.Context(), "listen", mediaFixture(t, "sample.mp3", "-f", "lavfi", "-i", "sine=duration=0.5"))
	if err != nil {
		t.Fatal(err)
	}
	script := `const listen = globalThis["mcp__astra-media__listen"]; self.log("Voice sample", await listen({path:"sample.mp3"}))`
	req := replRequest(t, script, "<log>Voice sample "+marker+"</log>")
	turn, err := translate(t.Context(), req, expandMedia)
	if err != nil {
		t.Fatal(err)
	}
	if len(turn.Input) != 1 || turn.Input[0]["type"] != "audio" {
		t.Fatal("missing audio in captioned output")
	}
}
