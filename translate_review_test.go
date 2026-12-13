package main

import (
	"bytes"
	"context"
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

const splitResults = `[{"role":"assistant","content":[` + readUse + `,` + findUse + `]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"B","content":[{"type":"tool_reference","tool_name":"Late"}]}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"A","content":"done"}]}]`

func callOrder(t *testing.T, tr translation) string {
	t.Helper()
	var order []string
	for _, raw := range tr.Input {
		var item functionOutputItem
		json.Unmarshal(raw, &item)
		if item.Type == "function_call_output" {
			order = append(order, item.CallID)
		}
	}
	return strings.Join(order, ",")
}

func TestSplitToolResultsAreSentInCallOrder(t *testing.T) {
	tr, err := translateBody(t, `{"tools":[{"name":"Late","input_schema":{},"defer_loading":true}],"messages":`+splitResults+`}`, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := callOrder(t, tr); got != "A,B" {
		t.Fatal(got)
	}
}

func TestAnnouncementOfASplitGroupFollowsItsLastOutput(t *testing.T) {
	tr, err := translateBody(t, `{"tools":[{"name":"Late","input_schema":{},"defer_loading":true}],"messages":`+splitResults+`}`, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := inputTypes(t, tr); got != "function_call,function_call,function_call_output,function_call_output,additional_tools" {
		t.Fatal(got)
	}
}

func TestAnnouncementOfAnInterruptedGroupFollowsItsOutput(t *testing.T) {
	tr, err := translateBody(t, `{"tools":[{"name":"Late","defer_loading":true,"input_schema":{}}],"messages":[{"role":"assistant","content":[{"type":"tool_search_tool_result","content":{"tool_references":[{"type":"tool_reference","tool_name":"Late"}]}},`+readUse+`]},{"role":"assistant","content":"next"},{"role":"user","content":"go"}]}`, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := inputTypes(t, tr); got != "message,function_call,function_call_output,additional_tools,message,message" {
		t.Fatal(got)
	}
}

func TestMediaOfASplitGroupFollowsItsLastOutput(t *testing.T) {
	marker := mediaPrefix + strings.Repeat("a", 32)
	body := `{"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"A","name":"mcp__astra-media__listen","input":{}},{"type":"tool_use","id":"B","name":"mcp__astra-media__listen","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"B","content":"` + marker + `"}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"A","content":"done"}]}]}`
	var req Request
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatal(err)
	}
	req.Model = "gpt-6.3-astra"
	tr, err := translate(t.Context(), req, testAccount, true, func(context.Context, string) ([]Object, error) {
		return []Object{{"type": "text", "text": "media"}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := inputTypes(t, tr); got != "function_call,function_call,function_call_output,function_call_output,message" {
		t.Fatal(got)
	}
}

func TestToolDefinedTwiceWithAndWithoutDeferLoadingIsAnnouncedOnce(t *testing.T) {
	tr, err := translateBody(t, `{"tools":[{"name":"Find","input_schema":{}},{"name":"Find","defer_loading":true,"input_schema":{}}],"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"A","content":[{"type":"tool_reference","tool_name":"Find"}]}]}]}`, true)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(tr.Tools) + strings.Count(string(encodeJSON(tr.Input)), `"type":"additional_tools"`); n != 1 {
		t.Fatalf("announced %d times", n)
	}
}

func TestDeferredToolIsAnnouncedAtItsFirstReference(t *testing.T) {
	ref := `{"role":"user","content":[{"type":"tool_result","tool_use_id":"x","content":[{"type":"tool_reference","tool_name":"Find"}]}]}`
	tr, err := translateBody(t, `{"tools":[{"name":"Find","defer_loading":true,"input_schema":{}}],"messages":[`+ref+`,{"role":"user","content":"next"},`+ref+`]}`, true)
	if err != nil {
		t.Fatal(err)
	}
	if got := inputTypes(t, tr); got != "additional_tools,message" {
		t.Fatal(got)
	}
}

func TestEstimateIgnoresProviderOnlyServerResultFields(t *testing.T) {
	build := func(n int) Request {
		p, _ := parseRequest([]byte(`{"model":"m","messages":[{"role":"assistant","content":[{"type":"advisor_tool_result","tool_use_id":"s","content":{"text":"advice","encrypted_content":"` + strings.Repeat("a", n) + `"}}]}]}`))
		return p.Request
	}
	if a, b := requestEstimate(build(0)), requestEstimate(build(40000)); a != b {
		t.Fatalf("estimated %d vs %d", a, b)
	}
}

func TestEstimateCountsToolResultText(t *testing.T) {
	p, _ := parseRequest([]byte(`{"messages":[{"role":"assistant","content":[` + readUse + `]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"A","content":"` + strings.Repeat("a", 400) + `"}]}]}`))
	if got := requestEstimate(p.Request); got < 100 {
		t.Fatalf("estimated %d", got)
	}
}

func TestCarrierWithACaseFoldedTypeKeyIsDropped(t *testing.T) {
	sig := carrierSignature(testAccount, "gpt-6.3-astra", json.RawMessage(`{"Type":"reasoning","encrypted_content":"e"}`))
	if got := inputOf(t, `[{"role":"assistant","content":[{"type":"thinking","thinking":"x","signature":"`+sig+`"}]}]`); got != "null" {
		t.Fatal(got)
	}
}

func TestCarrierWithARepeatedTypeKeyIsDropped(t *testing.T) {
	sig := carrierSignature(testAccount, "gpt-6.3-astra", json.RawMessage(`{"type":"reasoning","type":"reasoning","encrypted_content":"e"}`))
	if got := inputOf(t, `[{"role":"assistant","content":[{"type":"thinking","thinking":"x","signature":"`+sig+`"}]}]`); got != "null" {
		t.Fatal(got)
	}
}

func TestFirstToolResultForACallIsTheOutput(t *testing.T) {
	got := inputOf(t, `[{"role":"assistant","content":[{"type":"tool_use","id":"A","name":"Read","input":{}}]},`+
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"A","content":"first"},{"type":"tool_result","tool_use_id":"A","content":"second"}]}]`)
	if !strings.Contains(got, `"output":"first"`) {
		t.Fatal(got)
	}
}
