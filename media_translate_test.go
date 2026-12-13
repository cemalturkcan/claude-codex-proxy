package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

const aliasedListenREPL = `const listen = globalThis["mcp__astra-media__listen"]; self.log("Voice sample", await listen({path:"sample.wav"}))`

func toolRequest(t *testing.T, tool, code, output string) Request {
	t.Helper()
	call, err := json.Marshal([]Object{{"type": "tool_use", "name": tool, "id": "call", "input": Object{"code": code}}})
	if err != nil {
		t.Fatal(err)
	}
	result, err := json.Marshal([]Object{{"type": "tool_result", "tool_use_id": "call", "content": output}})
	if err != nil {
		t.Fatal(err)
	}
	return Request{Model: "gpt-6.3-astra", Messages: []Message{{"assistant", call}, {"user", result}}}
}

func replRequest(t *testing.T, code, logs string) Request {
	t.Helper()
	return toolRequest(t, "REPL", code, "<repl-output>\n"+logs+"\n<result/>\n</repl-output>")
}

func mediaInput(t *testing.T, req Request) string {
	t.Helper()
	tr, err := translate(t.Context(), req, testAccount, true, expandMedia)
	if err != nil {
		t.Fatal(err)
	}
	return string(encodeJSON(tr.Input))
}

func toolOutputText(t *testing.T, input string) string {
	t.Helper()
	var items []struct{ Type, Output string }
	json.Unmarshal([]byte(input), &items)
	for _, item := range items {
		if item.Type == "function_call_output" {
			return item.Output
		}
	}
	t.Fatal("no function_call_output")
	return ""
}

func mediaMessage(t *testing.T, input string) []struct{ Type, Text string } {
	t.Helper()
	var items []struct {
		Type    string
		Role    string
		Content []struct{ Type, Text string }
	}
	json.Unmarshal([]byte(input), &items)
	for _, item := range items {
		if item.Type == "message" && item.Role == "user" && len(item.Content) > 0 && item.Content[len(item.Content)-1].Type != "input_text" {
			return item.Content
		}
	}
	return nil
}

func TestREPLMarkerFromAliasedCallExpands(t *testing.T) {
	mediaEnv(t)
	marker := mark(t, "listen", toneFixture(t, 1))
	media := mediaMessage(t, mediaInput(t, replRequest(t, aliasedListenREPL, "<log>Voice sample "+marker+"</log>")))
	if len(media) != 1 || media[0].Type != "input_audio" {
		t.Fatal(media)
	}
}

func TestREPLMarkerSaysMediaAttachedBelow(t *testing.T) {
	mediaEnv(t)
	marker := mark(t, "listen", toneFixture(t, 1))
	if output := toolOutputText(t, mediaInput(t, replRequest(t, aliasedListenREPL, "<log>Voice sample "+marker+"</log>"))); !strings.Contains(output, "Voice sample Media attached below.") {
		t.Fatal(output)
	}
}

func TestREPLMarkerOutsideLogsExpands(t *testing.T) {
	mediaEnv(t)
	marker := mark(t, "listen", toneFixture(t, 1))
	req := toolRequest(t, "REPL", "return media", "<repl-output><result>"+marker+"</result></repl-output>")
	if media := mediaMessage(t, mediaInput(t, req)); len(media) != 1 || media[0].Type != "input_audio" {
		t.Fatal(media)
	}
}

func TestREPLMarkerWithoutRecordRendersUnavailable(t *testing.T) {
	mediaEnv(t)
	output := toolOutputText(t, mediaInput(t, replRequest(t, aliasedListenREPL, "<log>"+mediaPrefix+strings.Repeat("0", 32)+"</log>")))
	if !strings.Contains(output, "<log>[media no longer available]</log>") {
		t.Fatal(output)
	}
}

func TestDirectMarkerWithoutRecordRendersUnavailable(t *testing.T) {
	mediaEnv(t)
	req := toolRequest(t, "mcp__astra-media__listen", "", mediaPrefix+strings.Repeat("0", 32))
	if output := toolOutputText(t, mediaInput(t, req)); output != "[media no longer available]" {
		t.Fatal(output)
	}
}

func TestChangedSourceRendersUnavailable(t *testing.T) {
	mediaEnv(t)
	path := toneFixture(t, 1)
	marker := mark(t, "listen", path)
	if err := os.WriteFile(path, []byte("replaced"), 0600); err != nil {
		t.Fatal(err)
	}
	if output := toolOutputText(t, mediaInput(t, toolRequest(t, "mcp__astra-media__listen", "", marker))); output != "[media no longer available]" {
		t.Fatal(output)
	}
}

func TestDeletedSourceRendersUnavailable(t *testing.T) {
	mediaEnv(t)
	path := toneFixture(t, 1)
	marker := mark(t, "listen", path)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if output := toolOutputText(t, mediaInput(t, toolRequest(t, "mcp__astra-media__listen", "", marker))); output != "[media no longer available]" {
		t.Fatal(output)
	}
}

func TestMarkerInOtherToolResultIsRedacted(t *testing.T) {
	mediaEnv(t)
	marker := mark(t, "listen", toneFixture(t, 1))
	if input := mediaInput(t, toolRequest(t, "Read", "", "file says "+marker)); strings.Contains(input, mediaPrefix) {
		t.Fatal(input)
	}
}

func TestMarkerInOtherToolResultIsNotExpanded(t *testing.T) {
	mediaEnv(t)
	marker := mark(t, "listen", toneFixture(t, 1))
	if input := mediaInput(t, toolRequest(t, "Read", "", "file says "+marker)); strings.Contains(input, "input_audio") {
		t.Fatal(input)
	}
}

func TestMarkerInAssistantTextIsRedacted(t *testing.T) {
	got := inputOf(t, `[{"role":"assistant","content":"I saw astra-media:00112233445566778899aabbccddeeff"}]`)
	if strings.Contains(got, mediaPrefix) {
		t.Fatal(got)
	}
}

func TestMarkerInToolArgumentsIsRedacted(t *testing.T) {
	got := inputOf(t, `[{"role":"assistant","content":[{"type":"tool_use","name":"Bash","id":"A","input":{"command":"echo astra-media:00112233445566778899aabbccddeeff"}}]}]`)
	if strings.Contains(got, mediaPrefix) {
		t.Fatal(got)
	}
}

func TestMarkerInErrorResultIsNotExpanded(t *testing.T) {
	mediaEnv(t)
	marker := mark(t, "listen", toneFixture(t, 1))
	req := toolRequest(t, "REPL", "", "")
	result, _ := json.Marshal([]Object{{"type": "tool_result", "tool_use_id": "call", "is_error": true, "content": marker}})
	req.Messages[1].Content = result
	if input := mediaInput(t, req); strings.Contains(input, "input_audio") || strings.Contains(input, mediaPrefix) {
		t.Fatal(input)
	}
}

func TestMediaItemsAreByteIdenticalAcrossSteps(t *testing.T) {
	mediaEnv(t)
	marker := mark(t, "watch", mediaFixture(t, "clip.mp4", "-f", "lavfi", "-i", "testsrc2=size=32x24:rate=10:duration=1", "-f", "lavfi", "-i", "sine=sample_rate=8000:duration=1", "-c:v", "mpeg4"))
	req := replRequest(t, aliasedListenREPL, "<log>"+marker+"</log>")
	first := mediaInput(t, req)
	req.Messages = append(req.Messages, Message{"assistant", json.RawMessage(`"Seen."`)}, Message{"user", json.RawMessage(`"Again."`)})
	if second := mediaInput(t, req); !strings.HasPrefix(second, first[:len(first)-1]) {
		t.Fatal("history changed between steps")
	}
}

func TestMultipleREPLAttachmentsKeepOrder(t *testing.T) {
	mediaEnv(t)
	audio := mark(t, "listen", toneFixture(t, 1))
	video := mark(t, "watch", mediaFixture(t, "video.mp4", "-f", "lavfi", "-i", "testsrc2=size=32x24:rate=10:duration=0.5", "-c:v", "mpeg4"))
	media := mediaMessage(t, mediaInput(t, replRequest(t, "", "<log>[\""+video+"\",\""+audio+"\"]</log>")))
	if len(media) != 3 || media[0].Type != "input_text" || media[1].Type != "input_image" || media[2].Type != "input_audio" {
		t.Fatal(media)
	}
}

func TestMediaEstimateCountsAudioSeconds(t *testing.T) {
	mediaEnv(t)
	marker := mark(t, "listen", toneFixture(t, 2))
	if got := estimateTokens(replRequest(t, "", "<log>"+marker+"</log>"), 0); got != 20 {
		t.Fatal(got)
	}
}

func TestMediaEstimateCountsVideoFrames(t *testing.T) {
	mediaEnv(t)
	marker := mark(t, "watch", mediaFixture(t, "video.mp4", "-f", "lavfi", "-i", "testsrc2=size=32x24:rate=10:duration=2", "-c:v", "mpeg4"))
	if got := estimateTokens(replRequest(t, "", "<log>"+marker+"</log>"), 0); got != 4*510 {
		t.Fatal(got)
	}
}

func TestMediaFollowsToolAnnouncements(t *testing.T) {
	var req Request
	json.Unmarshal([]byte(`{"model":"gpt-6.3-astra","tools":[{"name":"WebFetch","defer_loading":true,"input_schema":{}}],"messages":[{"role":"assistant","content":[{"type":"tool_use","name":"ToolSearch","id":"S","input":{}},{"type":"tool_use","name":"mcp__astra-media__listen","id":"A","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"A","content":"astra-media:00112233445566778899aabbccddeeff"},{"type":"tool_result","tool_use_id":"S","content":[{"type":"tool_reference","tool_name":"WebFetch"}]}]}]}`), &req)
	tr, err := translate(t.Context(), req, testAccount, true, func(context.Context, string) ([]Object, error) {
		return []Object{{"type": "audio", "url": "data:audio/mpeg;base64,AAAA"}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var types []string
	for _, raw := range tr.Input {
		var item struct{ Type string }
		json.Unmarshal(raw, &item)
		types = append(types, item.Type)
	}
	if got := strings.Join(types, ","); got != "function_call,function_call,function_call_output,function_call_output,additional_tools,message" {
		t.Fatal(got)
	}
}

func TestTextNamingAMediaToolIsNotRedacted(t *testing.T) {
	if got := inputOf(t, `[{"role":"user","content":"call astra-media:listen on it"}]`); !strings.Contains(got, "astra-media:listen") {
		t.Fatal(got)
	}
}

func TestMarkerFollowedByMoreHexIsNotRedacted(t *testing.T) {
	text := mediaPrefix + strings.Repeat("a", 33)
	if got := inputOf(t, `[{"role":"user","content":"id `+text+`"}]`); !strings.Contains(got, text) {
		t.Fatal(got)
	}
}

func TestUppercaseHexAfterThePrefixIsNotRedacted(t *testing.T) {
	text := mediaPrefix + strings.Repeat("A", 32)
	if got := inputOf(t, `[{"role":"user","content":"id `+text+`"}]`); !strings.Contains(got, text) {
		t.Fatal(got)
	}
}

func TestMarkerInPollResultExpands(t *testing.T) {
	mediaEnv(t)
	marker := mark(t, "listen", toneFixture(t, 1))
	req := toolRequest(t, "Poll", "", "<event>script finished: "+marker+"</event>")
	if media := mediaMessage(t, mediaInput(t, req)); len(media) != 1 || media[0].Type != "input_audio" {
		t.Fatal(media)
	}
}

func TestLongerTextStartingWithAnExpandedMarkerIsKept(t *testing.T) {
	mediaEnv(t)
	marker := mark(t, "listen", toneFixture(t, 1))
	output := toolOutputText(t, mediaInput(t, toolRequest(t, "Poll", "", marker+" "+marker+"b")))
	if !strings.HasSuffix(output, " "+marker+"b") {
		t.Fatal(output)
	}
}

func TestMCPResultWithAstraOnlyNoteExpands(t *testing.T) {
	mediaEnv(t)
	text, _ := mediaRequest(t, "listen", toneFixture(t, 1))
	req := toolRequest(t, "mcp__astra-media__listen", "", text)
	if media := mediaMessage(t, mediaInput(t, req)); len(media) != 1 || media[0].Type != "input_audio" {
		t.Fatal(media)
	}
}

func TestMCPResultWithAstraOnlyNoteReadsAsAttachedMedia(t *testing.T) {
	mediaEnv(t)
	text, _ := mediaRequest(t, "listen", toneFixture(t, 1))
	output := toolOutputText(t, mediaInput(t, toolRequest(t, "mcp__astra-media__listen", "", text)))
	if !strings.HasPrefix(output, "Media attached below.") || !strings.HasSuffix(output, "\nOnly GPT-6.3 Astra can hear or see this reference; other models receive only this text.") || strings.Contains(output, mediaPrefix) {
		t.Fatal(output)
	}
}

func TestMCPResultWithAstraOnlyNoteInOtherToolIsRedacted(t *testing.T) {
	mediaEnv(t)
	text, _ := mediaRequest(t, "listen", toneFixture(t, 1))
	if input := mediaInput(t, toolRequest(t, "Read", "", text)); strings.Contains(input, mediaPrefix) {
		t.Fatal(input)
	}
}
