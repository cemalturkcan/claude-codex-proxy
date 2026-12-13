package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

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
	return Request{Model: "gpt-6.3-astra", Messages: []Message{{"assistant", call}, {"user", output}}}
}

func mediaInput(t *testing.T, req Request) []json.RawMessage {
	t.Helper()
	tr, err := translate(t.Context(), req, testAccount, true, expandMedia)
	if err != nil {
		t.Fatal(err)
	}
	return tr.Input
}

func mediaMessage(t *testing.T, input []json.RawMessage) []struct{ Type, Text string } {
	t.Helper()
	for _, raw := range input {
		var item struct {
			Type    string
			Role    string
			Content []struct{ Type, Text string }
		}
		json.Unmarshal(raw, &item)
		if item.Type == "message" && item.Role == "user" && len(item.Content) > 0 && item.Content[len(item.Content)-1].Type != "input_text" {
			return item.Content
		}
	}
	return nil
}

func TestREPLMedia(t *testing.T) {
	for _, test := range []struct {
		name, script string
		want         int
	}{
		{"called media", listenREPL, 1},
		{"other code", "self.log(await Read({file_path:\"recording.txt\"}))", 0},
		{"different tool", watchREPL, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := mediaFixture(t, "voice.mp3", "-f", "lavfi", "-i", "sine=duration=0.5")
			marker, failed := mediaRequest(t, "listen", path)
			if failed {
				t.Fatal("listen failed")
			}
			input := mediaInput(t, replRequest(t, test.script, "<log>"+marker+"</log>"))
			if count := strings.Count(string(encodeJSON(input)), `"type":"input_audio"`); count != test.want {
				t.Fatalf("got %d audio inputs", count)
			}
		})
	}
}

func TestExpiredREPLMedia(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	for _, marker := range []string{mediaPrefix + strings.Repeat("0", 32), mediaPrefix + "incomplete"} {
		_, err := translate(t.Context(), replRequest(t, listenREPL, "<log>"+marker+"</log>"), testAccount, true, expandMedia)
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
	input := mediaInput(t, req)
	var output struct{ Output string }
	json.Unmarshal(input[1], &output)
	media := mediaMessage(t, input)
	if strings.Contains(output.Output, mediaPrefix) || !strings.Contains(output.Output, "Previous attachment unavailable.") || !strings.Contains(output.Output, "Media attached below.") || len(media) != 1 || media[0].Type != "input_audio" {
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
		call, _ := json.Marshal([]Object{{"type": "tool_use", "name": test.name, "id": "call", "input": Object{"code": test.code}}})
		result, _ := json.Marshal([]Object{{"type": "tool_result", "tool_use_id": "call", "is_error": test.failed, "content": "<repl-output><log>" + marker + "</log></repl-output>"}})
		input := string(encodeJSON(mediaInput(t, Request{Model: "gpt-6.3-astra", Messages: []Message{{"assistant", call}, {"user", result}}})))
		if strings.Contains(input, "input_audio") || strings.Contains(input, mediaPrefix) {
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
		media := mediaMessage(t, mediaInput(t, req))
		if len(media) < 3 || media[0].Type != "input_text" || media[1].Type != "input_image" || media[len(media)-1].Type != "input_audio" {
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
	media := mediaMessage(t, mediaInput(t, replRequest(t, script, "<log>Voice sample "+marker+"</log>")))
	if len(media) != 1 || media[0].Type != "input_audio" {
		t.Fatal("missing audio in captioned output")
	}
}

func TestMediaFromMatchingToolOnly(t *testing.T) {
	var req Request
	json.Unmarshal([]byte(`{"model":"gpt-6.3-astra","messages":[{"role":"assistant","content":[{"type":"tool_use","name":"mcp__astra-media__listen","id":"A","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"A","content":[{"type":"text","text":"marker"}]},{"type":"text","text":"marker"}]}]}`), &req)
	var called []string
	_, err := translate(context.Background(), req, testAccount, true, func(_ context.Context, name, marker string) ([]Object, error) {
		called = append(called, name+" "+marker)
		return []Object{{"type": "audio", "url": "data:audio/mpeg;base64,YQ=="}}, nil
	})
	if err != nil || len(called) != 1 || called[0] != "mcp__astra-media__listen marker" {
		t.Fatal(err, called)
	}
}
