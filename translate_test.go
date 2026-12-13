package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const testAccount = "0123456789abcdef"

func translateBody(t *testing.T, raw string, lite bool) (translation, error) {
	t.Helper()
	var req Request
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatal(err)
	}
	if req.Model == "" {
		req.Model = "gpt-6.3-astra"
	}
	return translate(context.Background(), req, testAccount, lite, func(context.Context, string) ([]Object, error) { return nil, nil })
}

func inputOf(t *testing.T, messages string) string {
	t.Helper()
	tr, err := translateBody(t, `{"messages":`+messages+`}`, true)
	if err != nil {
		t.Fatal(err)
	}
	return string(encodeJSON(tr.Input))
}

func wantInput(t *testing.T, messages string, items ...string) {
	t.Helper()
	got := inputOf(t, messages)
	want := "[" + strings.Join(items, ",") + "]"
	if got != want {
		t.Fatalf("input\n%s\nwant\n%s", got, want)
	}
}

const (
	userHi    = `{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}`
	readCall  = `{"type":"function_call","name":"Read","arguments":"{\"path\":\"a\"}","call_id":"A"}`
	readUse   = `{"type":"tool_use","id":"A","name":"Read","input":{"path": "a"}}`
	findCall  = `{"type":"function_call","name":"Find","arguments":"{}","call_id":"B"}`
	findUse   = `{"type":"tool_use","id":"B","name":"Find","input":{}}`
	gifBase64 = "R0lGODlhAQABAAAAACw="
)

func TestUserTextBlocksShareOneMessage(t *testing.T) {
	wantInput(t, `[{"role":"user","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}]`,
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"a"},{"type":"input_text","text":"b"}]}`)
}

func TestStringAndOneBlockContentTranslateIdentically(t *testing.T) {
	if inputOf(t, `[{"role":"user","content":"hi"}]`) != inputOf(t, `[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]}]`) {
		t.Fatal("string and block forms differ")
	}
}

func TestUserBase64Image(t *testing.T) {
	wantInput(t, `[{"role":"user","content":[{"type":"text","text":"see"},{"type":"image","source":{"type":"base64","media_type":"image/gif","data":"`+gifBase64+`"}}]}]`,
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"see"},{"type":"input_image","image_url":"data:image/gif;base64,`+gifBase64+`"}]}`)
}

func TestUserURLImageIsNoted(t *testing.T) {
	wantInput(t, `[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"https://example.invalid/a.png"}}]}]`,
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"[image at https://example.invalid/a.png not loaded]"}]}`)
}

func TestTextDocumentIsInputText(t *testing.T) {
	wantInput(t, `[{"role":"user","content":[{"type":"document","source":{"type":"text","media_type":"text/plain","data":"doc body"}}]}]`,
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"doc body"}]}`)
}

func TestOtherDocumentIsNoted(t *testing.T) {
	wantInput(t, `[{"role":"user","content":[{"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"JVBERi0="}}]}]`,
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"[document not available to Astra]"}]}`)
}

func TestAssistantTextPhases(t *testing.T) {
	wantInput(t, `[{"role":"assistant","content":[{"type":"text","text":"one"},{"type":"text","text":"two"}]}]`,
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"one"}],"phase":"commentary"}`,
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"two"}],"phase":"final_answer"}`)
}

func TestAssistantTextBeforeToolUseIsCommentary(t *testing.T) {
	wantInput(t, `[{"role":"assistant","content":[{"type":"text","text":"looking"},`+readUse+`]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"A","content":"x"}]}]`,
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"looking"}],"phase":"commentary"}`,
		readCall,
		`{"type":"function_call_output","call_id":"A","output":"x"}`)
}

func TestAssistantTextAfterToolUseIsCommentary(t *testing.T) {
	got := inputOf(t, `[{"role":"assistant","content":[`+readUse+`,{"type":"text","text":"after"}]}]`)
	if !strings.Contains(got, `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"after"}],"phase":"commentary"}`) {
		t.Fatal(got)
	}
}

func TestValidCarrierIsReplayedVerbatim(t *testing.T) {
	item := `{"id":"rs_1","type":"reasoning","summary":[],"encrypted_content":"e"}`
	sig := carrierSignature(testAccount, "gpt-6.3-astra", json.RawMessage(item))
	wantInput(t, `[{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"`+sig+`"},{"type":"text","text":"ok"}]}]`,
		item,
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}],"phase":"final_answer"}`)
}

func TestCarrierForOtherAccountIsDropped(t *testing.T) {
	sig := carrierSignature("ffffffffffffffff", "gpt-6.3-astra", json.RawMessage(`{"type":"reasoning"}`))
	tr, _ := translateBody(t, `{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"x","signature":"`+sig+`"}]}]}`, true)
	if len(tr.Input) != 0 || tr.Dropped != 1 {
		t.Fatal(string(encodeJSON(tr.Input)))
	}
}

func TestCarrierForOtherModelIsDropped(t *testing.T) {
	sig := carrierSignature(testAccount, "gpt-other", json.RawMessage(`{"type":"reasoning"}`))
	if got := inputOf(t, `[{"role":"assistant","content":[{"type":"thinking","thinking":"x","signature":"`+sig+`"}]}]`); got != "null" {
		t.Fatal(got)
	}
}

func TestCarrierWhoseItemIsNotReasoningIsDropped(t *testing.T) {
	sig := carrierSignature(testAccount, "gpt-6.3-astra", json.RawMessage(`{"type":"message"}`))
	if got := inputOf(t, `[{"role":"assistant","content":[{"type":"thinking","thinking":"x","signature":"`+sig+`"}]}]`); got != "null" {
		t.Fatal(got)
	}
}

func TestKeepaliveCarrierIsDropped(t *testing.T) {
	if got := inputOf(t, `[{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"astra1.eyJ2IjoxLCJrIjoxfQ"}]}]`); got != "null" {
		t.Fatal(got)
	}
}

func TestOtherThinkingIsDropped(t *testing.T) {
	if got := inputOf(t, `[{"role":"assistant","content":[{"type":"thinking","thinking":"x","signature":"EqQBCkgIAR"},{"type":"redacted_thinking","data":"abc"}]}]`); got != "null" {
		t.Fatal(got)
	}
}

func TestToolUseIsFunctionCallWithCompactedArguments(t *testing.T) {
	wantInput(t, `[{"role":"assistant","content":[`+readUse+`]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"A","content":"x"}]}]`,
		readCall, `{"type":"function_call_output","call_id":"A","output":"x"}`)
}

func TestToolResultTextOnlyIsString(t *testing.T) {
	wantInput(t, `[{"role":"assistant","content":[`+readUse+`]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"A","content":[{"type":"text","text":"a"},{"type":"tool_reference","tool_name":"Grep"}]}]}]`,
		readCall, `{"type":"function_call_output","call_id":"A","output":"a\nTool loaded: Grep"}`)
}

func TestToolResultWithImageIsList(t *testing.T) {
	wantInput(t, `[{"role":"assistant","content":[`+readUse+`]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"A","content":[{"type":"text","text":"pic"},{"type":"image","source":{"type":"base64","media_type":"image/gif","data":"`+gifBase64+`"}}]}]}]`,
		readCall, `{"type":"function_call_output","call_id":"A","output":[{"type":"input_text","text":"pic"},{"type":"input_image","image_url":"data:image/gif;base64,`+gifBase64+`"}]}`)
}

func TestToolResultErrorIsPrefixed(t *testing.T) {
	wantInput(t, `[{"role":"assistant","content":[`+readUse+`]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"A","content":"missing","is_error":true}]}]`,
		readCall, `{"type":"function_call_output","call_id":"A","output":"ERROR: missing"}`)
}

func TestEmptyToolResultIsNoOutput(t *testing.T) {
	wantInput(t, `[{"role":"assistant","content":[`+readUse+`]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"A","content":[]}]}]`,
		readCall, `{"type":"function_call_output","call_id":"A","output":"(no output)"}`)
}

func TestToolResultDocumentAndUnknownParts(t *testing.T) {
	wantInput(t, `[{"role":"assistant","content":[`+readUse+`]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"A","content":[{"type":"document","source":{"type":"text","data":"d"}},{"type":"search_result","x":1}]}]}]`,
		readCall, `{"type":"function_call_output","call_id":"A","output":"d\n[search_result omitted]"}`)
}

func TestUnansweredCallGetsInterruptedOutput(t *testing.T) {
	wantInput(t, `[{"role":"assistant","content":[`+readUse+`]},{"role":"user","content":"stop"}]`,
		readCall, `{"type":"function_call_output","call_id":"A","output":"(interrupted before a result)"}`,
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"stop"}]}`)
}

func TestOutputWithoutCallIsDropped(t *testing.T) {
	wantInput(t, `[{"role":"user","content":[{"type":"tool_result","tool_use_id":"Z","content":"x"},{"type":"text","text":"hi"}]}]`, userHi)
}

func TestParallelCallsThenOutputsInCallOrder(t *testing.T) {
	wantInput(t, `[{"role":"assistant","content":[`+readUse+`,`+findUse+`]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"B","content":"b"},{"type":"tool_result","tool_use_id":"A","content":"a"}]}]`,
		readCall, findCall,
		`{"type":"function_call_output","call_id":"A","output":"a"}`,
		`{"type":"function_call_output","call_id":"B","output":"b"}`)
}

func TestServerToolUseWithWebSearchResult(t *testing.T) {
	wantInput(t, `[{"role":"assistant","content":[{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{"query": "go"}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[{"type":"web_search_result","title":"Go","url":"https://go.dev","encrypted_content":"secret"}]},{"type":"text","text":"done"}]}]`,
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"[web_search {\"query\":\"go\"}]"}],"phase":"commentary"}`,
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"Go — https://go.dev"}]}`,
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}],"phase":"final_answer"}`)
}

func TestServerWebFetchResult(t *testing.T) {
	got := inputOf(t, `[{"role":"assistant","content":[{"type":"server_tool_use","id":"s","name":"web_fetch","input":{}},{"type":"web_fetch_tool_result","tool_use_id":"s","content":{"type":"web_fetch_result","url":"https://a.invalid","content":{"type":"document","source":{"type":"text","data":"page"}}}}]}]`)
	if !strings.Contains(got, `"text":"https://a.invalid\npage"`) {
		t.Fatal(got)
	}
}

func TestServerCodeExecutionResult(t *testing.T) {
	got := inputOf(t, `[{"role":"assistant","content":[{"type":"server_tool_use","id":"s","name":"bash_code_execution","input":{}},{"type":"bash_code_execution_tool_result","tool_use_id":"s","content":{"type":"bash_code_execution_result","stdout":"out","stderr":"err","return_code":2}}]}]`)
	if !strings.Contains(got, `"text":"out\nerr\nreturn code 2"`) {
		t.Fatal(got)
	}
}

func TestServerToolSearchResult(t *testing.T) {
	got := inputOf(t, `[{"role":"assistant","content":[{"type":"server_tool_use","id":"s","name":"tool_search_tool_regex","input":{}},{"type":"tool_search_tool_result","tool_use_id":"s","content":{"type":"tool_search_tool_search_result","tool_references":[{"type":"tool_reference","tool_name":"Grep"}]}}]}]`)
	if !strings.Contains(got, `"text":"Grep"`) {
		t.Fatal(got)
	}
}

func TestOtherServerToolResultUsesTextFields(t *testing.T) {
	got := inputOf(t, `[{"role":"assistant","content":[{"type":"server_tool_use","id":"s","name":"advisor","input":{}},{"type":"advisor_tool_result","tool_use_id":"s","content":{"type":"advisor_result","text":"advice"}}]}]`)
	if !strings.Contains(got, `"text":"advice"`) {
		t.Fatal(got)
	}
}

func TestServerToolErrorUsesErrorCode(t *testing.T) {
	got := inputOf(t, `[{"role":"assistant","content":[{"type":"server_tool_use","id":"s","name":"web_search","input":{}},{"type":"web_search_tool_result","tool_use_id":"s","content":{"type":"web_search_tool_result_error","error_code":"max_uses_exceeded"}}]}]`)
	if !strings.Contains(got, `"text":"max_uses_exceeded"`) {
		t.Fatal(got)
	}
}

func TestServerToolResultWithoutTextIsOmitted(t *testing.T) {
	got := inputOf(t, `[{"role":"assistant","content":[{"type":"server_tool_use","id":"s","name":"x","input":{}},{"type":"mystery_tool_result","tool_use_id":"s","content":{"type":"m","n":1}}]}]`)
	if !strings.Contains(got, `"text":"[mystery_tool_result omitted]"`) {
		t.Fatal(got)
	}
}

func TestSystemRoleMessageIsDeveloper(t *testing.T) {
	wantInput(t, `[{"role":"user","content":"hi"},{"role":"system","content":"reminder"},{"role":"system","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}]`,
		userHi,
		`{"type":"message","role":"developer","content":[{"type":"input_text","text":"reminder"}]}`,
		`{"type":"message","role":"developer","content":[{"type":"input_text","text":"a"},{"type":"input_text","text":"b"}]}`)
}

func TestUnknownBlocksAreNoted(t *testing.T) {
	wantInput(t, `[{"role":"user","content":[{"type":"novel","x":1}]},{"role":"assistant","content":[{"type":"novel2"}]}]`,
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"[novel block omitted]"}]}`,
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"[novel2 block omitted]"}],"phase":"commentary"}`)
}

func TestRequestEndingInAssistantIsSentAsIs(t *testing.T) {
	wantInput(t, `[{"role":"user","content":"hi"},{"role":"assistant","content":"partial"}]`,
		userHi, `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"partial"}],"phase":"final_answer"}`)
}

func TestSystemBillingAndIdentityBlocksAreDropped(t *testing.T) {
	tr, err := translateBody(t, `{"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=1;"},{"type":"text","text":"You are Claude Code, Anthropic's official CLI for Claude."},{"type":"text","text":"You are a Claude agent, built on Anthropic's Claude Agent SDK."},{"type":"text","text":"Rules."},{"type":"text","text":"More. You are Claude Code, Anthropic's official CLI for Claude."}],"messages":[{"role":"user","content":"hi"}]}`, true)
	if err != nil || string(tr.Input[0]) != `{"type":"message","role":"developer","content":[{"type":"input_text","text":"Rules.\n\nMore. You are Claude Code, Anthropic's official CLI for Claude."}]}` {
		t.Fatal(err, string(tr.Input[0]))
	}
}

func TestSystemStringIsDeveloperMessage(t *testing.T) {
	tr, _ := translateBody(t, `{"system":"Be brief.","messages":[{"role":"user","content":"hi"}]}`, true)
	if string(tr.Input[0]) != `{"type":"message","role":"developer","content":[{"type":"input_text","text":"Be brief."}]}` {
		t.Fatal(string(tr.Input[0]))
	}
}

func TestEmptySystemPromptSendsNoDeveloperMessage(t *testing.T) {
	tr, _ := translateBody(t, `{"system":[{"type":"text","text":"x-anthropic-billing-header: a"},{"type":"text","text":""}],"messages":[{"role":"user","content":"hi"}]}`, true)
	if len(tr.Input) != 1 {
		t.Fatal(string(encodeJSON(tr.Input)))
	}
}

func TestServerToolsAndPlaceholderAreDropped(t *testing.T) {
	tr, err := translateBody(t, `{"tools":[{"type":"advisor_20260301","name":"advisor"},{"name":"DeferredToolPlaceholder","defer_loading":true,"input_schema":{}},{"type":"custom","name":"Read","input_schema":{}},{"name":"Bash","input_schema":{}}],"messages":[{"role":"user","content":"hi"}]}`, true)
	if err != nil || string(encodeJSON(tr.Tools)) != `[{"type":"function","name":"Read","description":"","strict":false,"parameters":{}},{"type":"function","name":"Bash","description":"","strict":false,"parameters":{}}]` {
		t.Fatal(err, string(encodeJSON(tr.Tools)))
	}
}

func TestToolSchemaBytesKeepKeyOrder(t *testing.T) {
	tr, _ := translateBody(t, `{"tools":[{"name":"T","input_schema":{"z":1, "a":{"y":2,"b":3}}}],"messages":[{"role":"user","content":"hi"}]}`, true)
	if !bytes.Contains(tr.Tools[0], []byte(`"parameters":{"z":1,"a":{"y":2,"b":3}}`)) {
		t.Fatal(string(tr.Tools[0]))
	}
}

func TestToolAdditionInSystemMessageIsAnnouncedThere(t *testing.T) {
	tr, err := translateBody(t, `{"tools":[{"name":"Read","input_schema":{}},{"name":"Late","input_schema":{}}],"messages":[{"role":"user","content":"hi"},{"role":"system","content":[{"type":"text","text":"tools changed"},{"type":"tool_addition","tool":{"name":"Late","description":"l","input_schema":{"type":"object"}}}]},{"role":"user","content":"go"}]}`, true)
	if err != nil {
		t.Fatal(err)
	}
	want := `[` + userHi + `,{"type":"message","role":"developer","content":[{"type":"input_text","text":"tools changed"}]},{"type":"additional_tools","role":"developer","tools":[{"type":"namespace","name":"functions","description":"","tools":[{"type":"function","name":"Late","description":"l","strict":false,"parameters":{"type":"object"}}]}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"go"}]}]`
	if string(encodeJSON(tr.Input)) != want || len(tr.Tools) != 1 {
		t.Fatalf("%s\n%s", encodeJSON(tr.Input), encodeJSON(tr.Tools))
	}
}

func TestDeferredToolIsAnnouncedAfterItsToolReference(t *testing.T) {
	tr, err := translateBody(t, `{"tools":[{"name":"ToolSearch","input_schema":{}},{"name":"WebFetch","defer_loading":true,"input_schema":{}},{"name":"Grep","defer_loading":true,"input_schema":{}}],"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"tool_use","id":"A","name":"ToolSearch","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"A","content":[{"type":"tool_reference","tool_name":"Grep"},{"type":"tool_reference","tool_name":"WebFetch"}]}]}]}`, true)
	if err != nil {
		t.Fatal(err)
	}
	last := string(tr.Input[len(tr.Input)-1])
	if last != `{"type":"additional_tools","role":"developer","tools":[{"type":"namespace","name":"functions","description":"","tools":[{"type":"function","name":"WebFetch","description":"","strict":false,"parameters":{}},{"type":"function","name":"Grep","description":"","strict":false,"parameters":{}}]}]}` || len(tr.Tools) != 1 {
		t.Fatal(last)
	}
}

func TestDeferredToolWithoutReferenceIsInHead(t *testing.T) {
	tr, _ := translateBody(t, `{"tools":[{"name":"WebFetch","defer_loading":true,"input_schema":{}}],"messages":[{"role":"user","content":"hi"}]}`, true)
	if len(tr.Tools) != 1 || len(tr.Input) != 1 {
		t.Fatal(string(encodeJSON(tr)))
	}
}

func TestClassicShapePutsLateToolsInTopLevelList(t *testing.T) {
	tr, _ := translateBody(t, `{"tools":[{"name":"WebFetch","defer_loading":true,"input_schema":{}}],"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"A","content":[{"type":"tool_reference","tool_name":"WebFetch"}]}]}]}`, false)
	if len(tr.Late) != 1 || len(tr.Input) != 0 {
		t.Fatal(string(encodeJSON(tr)))
	}
}

func TestMediaAttachmentFollowsToolOutputs(t *testing.T) {
	var req Request
	json.Unmarshal([]byte(`{"model":"gpt-6.3-astra","messages":[{"role":"assistant","content":[{"type":"tool_use","name":"mcp__astra-media__listen","id":"A","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"A","content":"astra-media:00112233445566778899aabbccddeeff"},{"type":"text","text":"what is it"}]}]}`), &req)
	tr, err := translate(context.Background(), req, testAccount, true, func(context.Context, string) ([]Object, error) {
		return []Object{{"type": "audio", "url": "data:audio/mpeg;base64,AAAA"}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `[{"type":"function_call","name":"mcp__astra-media__listen","arguments":"{}","call_id":"A"},{"type":"function_call_output","call_id":"A","output":"Media attached below."},{"type":"message","role":"user","content":[{"type":"input_audio","audio_url":"data:audio/mpeg;base64,AAAA"}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"what is it"}]}]`
	if string(encodeJSON(tr.Input)) != want {
		t.Fatal(string(encodeJSON(tr.Input)))
	}
}

func TestMediaMarkerInOrdinaryTextIsRedacted(t *testing.T) {
	got := inputOf(t, `[{"role":"user","content":"see astra-media:00112233445566778899aabbccddeeff"}]`)
	if strings.Contains(got, "astra-media:") {
		t.Fatal(got)
	}
}

var update = flag.Bool("update", false, "rewrite golden files")

func engineRequest(t *testing.T, name string) Request {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "engine", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var req Request
	if err := json.Unmarshal(data, &req); err != nil {
		t.Fatal(err)
	}
	return req
}

func engineInput(t *testing.T, name string) []json.RawMessage {
	t.Helper()
	req := engineRequest(t, name)
	tr, err := translate(context.Background(), req, testAccount, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	var sent struct{ Input []json.RawMessage }
	if err := json.Unmarshal(requestBody(req.Model, modelShape{Slug: req.Model, Lite: true, Summary: true, Verbosity: "low"}, tr, tr.Input, "00000000-0000-5000-8000-000000000000"), &sent); err != nil {
		t.Fatal(err)
	}
	return sent.Input
}

func TestGoldenTranslations(t *testing.T) {
	for _, name := range []string{"plain-12", "plain-13", "plain-1027", "plain-1028", "repl-12", "repl-13", "toolsearch-2", "model-switch", "thread-create", "non-stream", "advisor-tool", "fork-tool-result"} {
		t.Run(name, func(t *testing.T) {
			req := engineRequest(t, name)
			tr, err := translate(context.Background(), req, testAccount, true, nil)
			if err != nil {
				t.Fatal(err)
			}
			got := requestBody(req.Model, modelShape{Slug: req.Model, Lite: true, Summary: true, Verbosity: "low"}, tr, tr.Input, "00000000-0000-5000-8000-000000000000")
			var pretty bytes.Buffer
			json.Indent(&pretty, got, "", " ")
			path := filepath.Join("testdata", "golden", name+".json")
			if *update {
				os.MkdirAll(filepath.Dir(path), 0o755)
				os.WriteFile(path, pretty.Bytes(), 0o644)
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(pretty.Bytes(), want) {
				t.Fatalf("golden %s differs", name)
			}
		})
	}
}

func TestConsecutiveStepsKeepInputPrefix(t *testing.T) {
	for _, pair := range [][2]string{{"plain-1027", "plain-1028"}, {"repl-12", "repl-13"}, {"plain-12", "plain-13"}} {
		t.Run(pair[0], func(t *testing.T) {
			before, after := engineInput(t, pair[0]), engineInput(t, pair[1])
			if len(after) <= len(before) {
				t.Fatalf("step %s has %d items, step %s %d", pair[1], len(after), pair[0], len(before))
			}
			for i := range before {
				if !bytes.Equal(before[i], after[i]) {
					t.Fatalf("item %d differs:\n%s\n%s", i, before[i], after[i])
				}
			}
		})
	}
}

func TestGoldenToolSearchAnnouncesWebFetchAfterReference(t *testing.T) {
	input := engineInput(t, "toolsearch-2")
	last := string(input[len(input)-1])
	if !strings.HasPrefix(last, `{"type":"additional_tools"`) || !strings.Contains(last, `"name":"WebFetch"`) {
		t.Fatal(last)
	}
}

func TestEngineTestdataIsScrubbed(t *testing.T) {
	account := regexp.MustCompile(`account_uuid\\?":\\?"([^"\\]*)`)
	files, _ := filepath.Glob(filepath.Join("testdata", "*", "*.json"))
	if len(files) == 0 {
		t.Fatal("no testdata")
	}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, leak := range []string{"@", "/home/"} {
			if bytes.Contains(data, []byte(leak)) {
				t.Errorf("%s contains %q", file, leak)
			}
		}
		for _, m := range account.FindAllSubmatch(data, -1) {
			if string(m[1]) != "ACCOUNT-UUID" && string(m[1]) != "" {
				t.Errorf("%s contains an account_uuid value", file)
			}
		}
	}
}
