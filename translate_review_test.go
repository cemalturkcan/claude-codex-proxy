package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

const toolAddition = `{"role":"system","content":[{"type":"tool_addition","tool":{"name":"Find","input_schema":{"type":"object"}}}]}`

func TestRepeatedToolAdditionIsAnnouncedOnce(t *testing.T) {
	got := inputOf(t, "["+toolAddition+","+toolAddition+"]")
	if n := strings.Count(got, `"type":"additional_tools"`); n != 1 {
		t.Fatalf("%d announcements", n)
	}
}

func TestToolAdditionWithInvalidNameIsRejected(t *testing.T) {
	_, err := translateBody(t, `{"messages":[{"role":"system","content":[{"type":"tool_addition","tool":{"name":"bad.name","input_schema":{}}}]},{"role":"user","content":"x"}]}`, true)
	wantAPIError(t, err, 400, "invalid_request_error", `Tool name "bad.name" is not supported by Astra.`)
}

func TestUnknownBlockFieldsOfAnyTypeAreNotAnError(t *testing.T) {
	search := `{"type":"search_result","source":"https://example.invalid/doc","title":"Doc","content":[{"type":"text","text":"body"}]}`
	for name, msgs := range map[string]string{
		"user block":       `[{"role":"user","content":[{"type":"text","text":"see"},` + search + `]}]`,
		"tool_result part": `[{"role":"assistant","content":[` + readUse + `]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"A","content":[` + search + `]}]}]`,
		"novel name field": `[{"role":"assistant","content":[{"type":"novel","name":{"first":"x"}}]}]`,
		"novel id number":  `[{"role":"user","content":[{"type":"novel","id":7}]}]`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := translateBody(t, `{"messages":`+msgs+`}`, true); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestServerResultTextFieldsKeepDocumentOrder(t *testing.T) {
	got := inputOf(t, `[{"role":"assistant","content":[{"type":"server_tool_use","id":"s1","name":"advisor","input":{}},{"type":"advisor_tool_result","tool_use_id":"s1","content":{"type":"advisor_result","a":{"text":"one"},"b":{"text":"two"},"c":{"text":"three"},"d":{"text":"four"}}}]}]`)
	if !strings.Contains(got, `"text":"one\ntwo\nthree\nfour"`) {
		t.Fatal(got)
	}
}

func forgedCarrier(item string) string {
	data := `{"v":1,"a":"` + testAccount + `","m":"gpt-6.3-astra","i":` + item + `}`
	return carrierPrefix + base64.RawURLEncoding.EncodeToString([]byte(data))
}

func TestCarrierItemTypeIsReadExactly(t *testing.T) {
	for name, item := range map[string]string{
		"case variant key":     `{"type":"message","role":"developer","content":[],"TYPE":"reasoning"}`,
		"case variant reason":  `{"type":"reasoning","Type":"message","role":"developer","content":[]}`,
		"duplicate key":        `{"type":"function_call_output","call_id":"x","output":"o","type":"reasoning"}`,
		"first-wins duplicate": `{"type":"reasoning","type":"message","role":"developer","content":[]}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, ok := carrierItem(forgedCarrier(item), testAccount, "gpt-6.3-astra"); ok {
				t.Fatal("accepted")
			}
		})
	}
}

func TestReasoningCarrierItemIsAccepted(t *testing.T) {
	if _, ok := carrierItem(forgedCarrier(`{"type":"reasoning","summary":[],"encrypted_content":"e"}`), testAccount, "gpt-6.3-astra"); !ok {
		t.Fatal("rejected")
	}
}

func TestArrayContentOfOtherServerToolKeepsItsText(t *testing.T) {
	got := inputOf(t, `[{"role":"assistant","content":[{"type":"server_tool_use","id":"s1","name":"advisor","input":{}},{"type":"advisor_tool_result","tool_use_id":"s1","content":[{"type":"text","text":"ADVICE"}]}]}]`)
	if !strings.Contains(got, `"text":"ADVICE"`) {
		t.Fatal(got)
	}
}

func TestToolResultsSplitOverTwoUserMessagesAreKept(t *testing.T) {
	got := inputOf(t, `[{"role":"assistant","content":[`+readUse+`,`+findUse+`]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"A","content":"result A"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"B","content":"result B"}]}]`)
	if !strings.Contains(got, `{"type":"function_call_output","call_id":"B","output":"result B"}`) {
		t.Fatal(got)
	}
}

func TestToolResultAfterAnotherAssistantMessageIsKept(t *testing.T) {
	got := inputOf(t, `[{"role":"assistant","content":[`+readUse+`]},{"role":"assistant","content":[{"type":"text","text":"more"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"A","content":"result A"}]}]`)
	if !strings.Contains(got, `{"type":"function_call_output","call_id":"A","output":"result A"}`) {
		t.Fatal(got)
	}
}

func TestUnansweredCallBeforeTheNextAssistantMessageIsInterrupted(t *testing.T) {
	wantInput(t, `[{"role":"assistant","content":[`+readUse+`]},{"role":"assistant","content":"more"}]`,
		readCall, `{"type":"function_call_output","call_id":"A","output":"(interrupted before a result)"}`,
		`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"more"}],"phase":"final_answer"}`)
}

func TestUnansweredCallAtTheEndIsInterrupted(t *testing.T) {
	wantInput(t, `[{"role":"assistant","content":[`+readUse+`]}]`,
		readCall, `{"type":"function_call_output","call_id":"A","output":"(interrupted before a result)"}`)
}

func TestReferencedToolWithoutDeferLoadingStaysInHead(t *testing.T) {
	tr, err := translateBody(t, `{"tools":[{"name":"WebFetch","input_schema":{}}],"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"A","content":[{"type":"tool_reference","tool_name":"WebFetch"}]}]}]}`, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(tr.Tools) != 1 || strings.Contains(string(encodeJSON(tr.Input)), "additional_tools") {
		t.Fatal(string(encodeJSON(tr.Input)))
	}
}

func inputTypes(t *testing.T, tr translation) string {
	var types []string
	for _, raw := range tr.Input {
		var item struct{ Type string }
		json.Unmarshal(raw, &item)
		types = append(types, item.Type)
	}
	return strings.Join(types, ",")
}

func TestAnnouncementFromAnAssistantMessageFollowsTheToolResultGroup(t *testing.T) {
	tr, err := translateBody(t, `{"tools":[{"name":"Read","input_schema":{}},{"name":"Late","defer_loading":true,"input_schema":{}}],"messages":[{"role":"assistant","content":[{"type":"server_tool_use","id":"s1","name":"tool_search","input":{}},{"type":"tool_search_tool_result","tool_use_id":"s1","content":{"type":"tool_search_tool_search_result","tool_references":[{"type":"tool_reference","tool_name":"Late"}]}},`+readUse+`]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"A","content":"r"}]}]}`, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := inputTypes(t, tr); got != "message,message,function_call,function_call_output,additional_tools" {
		t.Fatal(got)
	}
}

func TestImageWithOtherSourceIsOmitted(t *testing.T) {
	wantInput(t, `[{"role":"user","content":[{"type":"image","source":{"type":"file","file_id":"f"}}]}]`,
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"[image omitted]"}]}`)
}

func TestImageWithEmptyDataIsOmitted(t *testing.T) {
	wantInput(t, `[{"role":"user","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":""}}]}]`,
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"[image omitted]"}]}`)
}

func TestToolResultOfEmptyTextsIsNoOutput(t *testing.T) {
	wantInput(t, `[{"role":"assistant","content":[`+readUse+`]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"A","content":[{"type":"text","text":""},{"type":"text","text":""}]}]}]`,
		readCall, `{"type":"function_call_output","call_id":"A","output":"(no output)"}`)
}

func TestEmptyUserTextSendsNoMessage(t *testing.T) {
	wantInput(t, `[{"role":"user","content":""},{"role":"user","content":[{"type":"text","text":""}]},{"role":"user","content":"hi"}]`, userHi)
}

func TestEmptyAssistantTextSendsNoMessage(t *testing.T) {
	wantInput(t, `[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"text","text":"done"},{"type":"text","text":""}]}]`,
		userHi, `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}],"phase":"final_answer"}`)
}

func TestEmptyWebSearchResultIsOmitted(t *testing.T) {
	got := inputOf(t, `[{"role":"assistant","content":[{"type":"server_tool_use","id":"s1","name":"web_search","input":{}},{"type":"web_search_tool_result","tool_use_id":"s1","content":[]}]}]`)
	if !strings.Contains(got, `"text":"[web_search_tool_result omitted]"`) {
		t.Fatal(got)
	}
}

func TestContinuationItemsMatchTheTranslatorsItems(t *testing.T) {
	env := newTestEnv(t, sse(itemDone(0, backendMessage("m", "said "+mediaPrefix+strings.Repeat("1", 32))), endTurnFalse(usage1000)), okText)
	w := env.post(t, "/v1/messages", plainNoStream)
	var msg struct {
		Role    string
		Content []any
	}
	if err := json.Unmarshal(w.Body.Bytes(), &msg); err != nil {
		t.Fatal(err)
	}
	content := append(msg.Content, Object{"type": "text", "text": "ok"})
	tr, err := translateBody(t, string(encodeJSON(Object{"messages": []Object{{"role": msg.Role, "content": content}}})), true)
	if err != nil {
		t.Fatal(err)
	}
	var sent struct{ Input []json.RawMessage }
	json.Unmarshal(env.codex.posts()[1].Body, &sent)
	if !bytes.Equal(sent.Input[len(sent.Input)-1], tr.Input[0]) {
		t.Fatalf("continuation %s, replay %s", sent.Input[len(sent.Input)-1], tr.Input[0])
	}
}
