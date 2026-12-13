package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

type mediaExpander func(context.Context, string, string) ([]Object, error)

type block struct {
	Tool      Tool            `json:"tool"`
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Thinking  string          `json:"thinking"`
	Signature string          `json:"signature"`
	Name      string          `json:"name"`
	ToolName  string          `json:"tool_name"`
	ID        string          `json:"id"`
	ToolID    string          `json:"tool_use_id"`
	Input     json.RawMessage `json:"input"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
	Source    struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
		URL       string `json:"url"`
	} `json:"source"`
}

func blocks(raw json.RawMessage) ([]block, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		return []block{{Type: "text", Text: s}}, nil
	}
	var items []block
	err := json.Unmarshal(raw, &items)
	return items, err
}

type textPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type imagePart struct {
	Type     string `json:"type"`
	ImageURL string `json:"image_url"`
}

type audioPart struct {
	Type     string `json:"type"`
	AudioURL string `json:"audio_url"`
}

type messageItem struct {
	Type    string `json:"type"`
	Role    string `json:"role"`
	Content []any  `json:"content"`
	Phase   string `json:"phase,omitempty"`
}

type functionCallItem struct {
	Type      string `json:"type"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	CallID    string `json:"call_id"`
}

type functionOutputItem struct {
	Type   string `json:"type"`
	CallID string `json:"call_id"`
	Output any    `json:"output"`
}

type functionTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Strict      bool            `json:"strict"`
	Parameters  json.RawMessage `json:"parameters"`
}

type namespaceTool struct {
	Type        string            `json:"type"`
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Tools       []json.RawMessage `json:"tools"`
}

type additionalToolsItem struct {
	Type  string          `json:"type"`
	Role  string          `json:"role"`
	Tools []namespaceTool `json:"tools"`
}

const (
	phaseCommentary  = "commentary"
	phaseFinalAnswer = "final_answer"
	carrierPrefix    = "astra1."
)

var (
	toolNamePattern  = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	identityLines    = []string{"You are a Claude agent, built on Anthropic's Claude Agent SDK.", "You are Claude Code, Anthropic's official CLI for Claude."}
	efforts          = []string{"low", "medium", "high", "xhigh", "max"}
	serverToolResult = regexp.MustCompile(`^[a-z_]+_tool_result$`)
)

type translation struct {
	Tools   []json.RawMessage
	Late    []json.RawMessage
	Input   []json.RawMessage
	Effort  string
	Choice  string
	Format  json.RawMessage
	Dropped int
}

type translator struct {
	ctx      context.Context
	model    string
	account  string
	lite     bool
	expand   mediaExpander
	out      translation
	defs     map[string]json.RawMessage
	order    []string
	announce map[int][]string
	pending  []block
	server   map[string]string
}

func invalidRequest(format string, args ...any) *APIError {
	return &APIError{400, "invalid_request_error", fmt.Sprintf(format, args...)}
}

func assistantTextItem(text, phase string) json.RawMessage {
	return encodeJSON(messageItem{Type: "message", Role: "assistant", Content: []any{textPart{"output_text", text}}, Phase: phase})
}

func additionalTools(defs []json.RawMessage) json.RawMessage {
	return encodeJSON(additionalToolsItem{Type: "additional_tools", Role: "developer", Tools: []namespaceTool{{Type: "namespace", Name: "functions", Description: "", Tools: defs}}})
}

func translate(ctx context.Context, req Request, account string, lite bool, expand mediaExpander) (translation, error) {
	t := &translator{ctx: ctx, model: req.Model, account: account, lite: lite, expand: expand, defs: map[string]json.RawMessage{}, announce: map[int][]string{}, server: map[string]string{}}
	if err := t.options(req); err != nil {
		return translation{}, err
	}
	if err := t.tools(req); err != nil {
		return translation{}, err
	}
	if err := t.system(req.System); err != nil {
		return translation{}, err
	}
	for i, msg := range req.Messages {
		if err := t.message(i, msg, i == len(req.Messages)-1); err != nil {
			return translation{}, err
		}
	}
	t.flushPending(nil)
	return t.out, nil
}

func (t *translator) options(req Request) error {
	t.out.Choice = "auto"
	if c := req.ToolChoice; c != nil {
		switch c.Type {
		case "", "auto":
		case "none":
			t.out.Choice = "none"
		default:
			return invalidRequest("tool_choice %s is not supported for Astra", c.Type)
		}
	}
	t.out.Effort = "high"
	var effort string
	if json.Unmarshal(req.OutputConfig.Effort, &effort) == nil && slices.Contains(efforts, effort) {
		t.out.Effort = effort
	}
	if f := req.OutputConfig.Format; f != nil && f.Type == "json_schema" {
		schema, ok := compactJSON(f.Schema)
		if !ok {
			return invalidRequest("output_config.format.schema is not valid JSON")
		}
		t.out.Format = schema
	}
	return nil
}

func usableTool(tool Tool) bool {
	return (tool.Type == "" || tool.Type == "custom") && tool.Name != "DeferredToolPlaceholder"
}

func (t *translator) define(tool Tool) error {
	if !toolNamePattern.MatchString(tool.Name) {
		return invalidRequest("Tool name %q is not supported by Astra.", tool.Name)
	}
	schema, ok := compactJSON(tool.Schema)
	if !ok {
		return invalidRequest("Tool %s has no valid input_schema.", tool.Name)
	}
	if _, seen := t.defs[tool.Name]; !seen {
		t.order = append(t.order, tool.Name)
	}
	t.defs[tool.Name] = encodeJSON(functionTool{Type: "function", Name: tool.Name, Description: tool.Description, Strict: false, Parameters: schema})
	return nil
}

func (t *translator) tools(req Request) error {
	added := map[string]bool{}
	references := map[string]int{}
	for i, msg := range req.Messages {
		items, err := blocks(msg.Content)
		if err != nil {
			return invalidRequest("messages.%d.content is not valid", i)
		}
		for _, b := range items {
			switch {
			case b.Type == "tool_addition" && msg.Role == "system":
				added[b.Tool.Name] = true
			case b.Type == "tool_result":
				parts, _ := blocks(b.Content)
				for _, p := range parts {
					if p.Type == "tool_reference" {
						if _, ok := references[p.ToolName]; !ok {
							references[p.ToolName] = i
						}
					}
				}
			case b.Type == "tool_search_tool_result":
				for _, name := range toolSearchNames(b.Content) {
					if _, ok := references[name]; !ok {
						references[name] = i
					}
				}
			}
		}
	}
	var head []string
	for _, tool := range req.Tools {
		if !usableTool(tool) || added[tool.Name] {
			continue
		}
		if err := t.define(tool); err != nil {
			return err
		}
		if at, ok := references[tool.Name]; ok && tool.DeferLoading {
			if !slices.Contains(t.announce[at], tool.Name) {
				t.announce[at] = append(t.announce[at], tool.Name)
			}
			continue
		}
		if !slices.Contains(head, tool.Name) {
			head = append(head, tool.Name)
		}
	}
	for _, name := range head {
		t.out.Tools = append(t.out.Tools, t.defs[name])
	}
	return nil
}

func toolSearchNames(raw json.RawMessage) []string {
	var result struct {
		References []block `json:"tool_references"`
	}
	json.Unmarshal(raw, &result)
	var names []string
	for _, r := range result.References {
		names = append(names, r.ToolName)
	}
	return names
}

func (t *translator) emit(item json.RawMessage) {
	t.out.Input = append(t.out.Input, item)
}

func (t *translator) emitTools(names []string) {
	var defs []json.RawMessage
	for _, name := range names {
		defs = append(defs, t.defs[name])
	}
	if len(defs) == 0 {
		return
	}
	if t.lite {
		t.emit(additionalTools(defs))
		return
	}
	t.out.Late = append(t.out.Late, defs...)
}

func (t *translator) system(raw json.RawMessage) error {
	items, err := blocks(raw)
	if err != nil {
		return invalidRequest("system is not valid")
	}
	var texts []string
	for _, b := range items {
		text := strings.TrimSpace(b.Text)
		if b.Type != "text" || strings.HasPrefix(text, "x-anthropic-billing-header") || slices.Contains(identityLines, text) {
			continue
		}
		texts = append(texts, b.Text)
	}
	if prompt := strings.Join(texts, "\n\n"); prompt != "" {
		t.emit(encodeJSON(messageItem{Type: "message", Role: "developer", Content: []any{textPart{"input_text", prompt}}}))
	}
	return nil
}

func (t *translator) message(index int, msg Message, current bool) error {
	items, err := blocks(msg.Content)
	if err != nil {
		return invalidRequest("messages.%d.content is not valid", index)
	}
	switch msg.Role {
	case "system":
		t.systemMessage(items)
	case "assistant":
		t.flushPending(nil)
		t.assistant(items)
		t.emitTools(t.announce[index])
	case "user":
		return t.user(index, items, current)
	default:
		return invalidRequest("messages.%d.role %q is not supported", index, msg.Role)
	}
	return nil
}

func (t *translator) systemMessage(items []block) {
	var parts []any
	flush := func() {
		if len(parts) > 0 {
			t.emit(encodeJSON(messageItem{Type: "message", Role: "developer", Content: parts}))
			parts = nil
		}
	}
	for _, b := range items {
		switch b.Type {
		case "text":
			parts = append(parts, textPart{"input_text", b.Text})
		case "tool_addition":
			flush()
			if usableTool(b.Tool) && t.define(b.Tool) == nil {
				t.emitTools([]string{b.Tool.Name})
			}
		default:
			parts = append(parts, textPart{"input_text", omitted(b.Type)})
		}
	}
	flush()
}

func omitted(kind string) string {
	return "[" + kind + " block omitted]"
}

func (t *translator) assistant(items []block) {
	hasCall := slices.ContainsFunc(items, func(b block) bool { return b.Type == "tool_use" })
	for i, b := range items {
		switch {
		case b.Type == "text":
			phase := phaseCommentary
			if i == len(items)-1 && !hasCall {
				phase = phaseFinalAnswer
			}
			t.emit(assistantTextItem(b.Text, phase))
		case b.Type == "thinking":
			if item, ok := carrierItem(b.Signature, t.account, t.model); ok {
				t.emit(item)
			} else {
				t.out.Dropped++
			}
		case b.Type == "redacted_thinking":
			t.out.Dropped++
		case b.Type == "tool_use":
			t.emit(encodeJSON(functionCallItem{Type: "function_call", Name: b.Name, Arguments: redactMedia(string(toolArguments(b.Input))), CallID: b.ID}))
			t.pending = append(t.pending, b)
		case b.Type == "server_tool_use":
			t.server[b.ID] = b.Name
			t.emit(assistantTextItem("["+b.Name+" "+string(toolArguments(b.Input))+"]", phaseCommentary))
		case serverToolResult.MatchString(b.Type):
			t.emit(encodeJSON(messageItem{Type: "message", Role: "user", Content: []any{textPart{"input_text", serverResultText(b)}}}))
		default:
			t.emit(assistantTextItem(omitted(b.Type), phaseCommentary))
		}
	}
}

func toolArguments(input json.RawMessage) json.RawMessage {
	if args, ok := compactJSON(input); ok {
		return args
	}
	return json.RawMessage("{}")
}

func carrierItem(signature, account, model string) (json.RawMessage, bool) {
	encoded, ok := strings.CutPrefix(signature, carrierPrefix)
	if !ok {
		return nil, false
	}
	data, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return nil, false
	}
	var carrier struct {
		V int             `json:"v"`
		A string          `json:"a"`
		M string          `json:"m"`
		I json.RawMessage `json:"i"`
	}
	if json.Unmarshal(data, &carrier) != nil || carrier.V != 1 || carrier.A != account || carrier.M != model {
		return nil, false
	}
	var item struct {
		Type string `json:"type"`
	}
	if len(carrier.I) == 0 || carrier.I[0] != '{' || json.Unmarshal(carrier.I, &item) != nil || item.Type != "reasoning" {
		return nil, false
	}
	return carrier.I, true
}

func carrierSignature(account, model string, item json.RawMessage) string {
	data := `{"v":1,"a":` + string(encodeJSON(account)) + `,"m":` + string(encodeJSON(model)) + `,"i":` + string(item) + `}`
	return carrierPrefix + base64.RawURLEncoding.EncodeToString([]byte(data))
}

func serverResultText(b block) string {
	var result struct {
		Type       string  `json:"type"`
		ErrorCode  string  `json:"error_code"`
		URL        string  `json:"url"`
		Stdout     string  `json:"stdout"`
		Stderr     string  `json:"stderr"`
		ReturnCode *int    `json:"return_code"`
		Content    block   `json:"content"`
		References []block `json:"tool_references"`
	}
	if len(b.Content) > 0 && b.Content[0] == '[' {
		var results []struct{ Title, URL string }
		json.Unmarshal(b.Content, &results)
		var lines []string
		for _, r := range results {
			lines = append(lines, r.Title+" — "+r.URL)
		}
		return strings.Join(lines, "\n")
	}
	json.Unmarshal(b.Content, &result)
	if result.ErrorCode != "" {
		return result.ErrorCode
	}
	switch b.Type {
	case "web_fetch_tool_result":
		text := documentText(result.Content)
		return strings.TrimSpace(result.URL + "\n" + text)
	case "code_execution_tool_result", "bash_code_execution_tool_result", "text_editor_code_execution_tool_result":
		var lines []string
		for _, v := range []string{result.Stdout, result.Stderr} {
			if v != "" {
				lines = append(lines, v)
			}
		}
		if result.ReturnCode != nil {
			lines = append(lines, fmt.Sprintf("return code %d", *result.ReturnCode))
		}
		return strings.Join(lines, "\n")
	case "tool_search_tool_result":
		var names []string
		for _, r := range result.References {
			names = append(names, r.ToolName)
		}
		return strings.Join(names, "\n")
	}
	if texts := textFields(b.Content); len(texts) > 0 {
		return strings.Join(texts, "\n")
	}
	return "[" + b.Type + " omitted]"
}

func textFields(raw json.RawMessage) []string {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return nil
	}
	var texts []string
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case map[string]any:
			if text, ok := v["text"].(string); ok {
				texts = append(texts, text)
			}
			for key, child := range v {
				if key != "text" && key != "encrypted_content" {
					walk(child)
				}
			}
		case []any:
			for _, child := range v {
				walk(child)
			}
		}
	}
	walk(value)
	return texts
}

func documentText(b block) string {
	if b.Source.Type == "text" {
		return b.Source.Data
	}
	return "[document not available to Astra]"
}

func (t *translator) user(index int, items []block, current bool) error {
	results := map[string]block{}
	var parts []any
	for _, b := range items {
		switch b.Type {
		case "tool_result":
			if _, seen := results[b.ToolID]; !seen {
				results[b.ToolID] = b
			}
		case "text":
			parts = append(parts, textPart{"input_text", redactMedia(b.Text)})
		case "image":
			parts = append(parts, imageInput(b))
		case "document":
			parts = append(parts, textPart{"input_text", documentText(b)})
		default:
			parts = append(parts, textPart{"input_text", omitted(b.Type)})
		}
	}
	media, err := t.flushPending(func(call block) (any, []any, bool, error) {
		result, ok := results[call.ID]
		if !ok {
			return nil, nil, false, nil
		}
		output, media, err := t.toolOutput(result, call, current)
		return output, media, true, err
	})
	if err != nil {
		return err
	}
	t.emitTools(t.announce[index])
	if len(media) > 0 {
		t.emit(encodeJSON(messageItem{Type: "message", Role: "user", Content: media}))
	}
	if len(parts) > 0 {
		t.emit(encodeJSON(messageItem{Type: "message", Role: "user", Content: parts}))
	}
	return nil
}

func (t *translator) flushPending(answer func(block) (any, []any, bool, error)) ([]any, error) {
	var media []any
	for _, call := range t.pending {
		var output any = "(interrupted before a result)"
		if answer != nil {
			result, attached, ok, err := answer(call)
			if err != nil {
				return nil, err
			}
			if ok {
				output = result
				media = append(media, attached...)
			}
		}
		t.emit(encodeJSON(functionOutputItem{Type: "function_call_output", CallID: call.ID, Output: output}))
	}
	t.pending = nil
	return media, nil
}

func imageInput(b block) any {
	if b.Source.Type == "url" {
		return textPart{"input_text", "[image at " + b.Source.URL + " not loaded]"}
	}
	return imagePart{"input_image", "data:" + b.Source.MediaType + ";base64," + b.Source.Data}
}

func (t *translator) toolOutput(b, call block, current bool) (any, []any, error) {
	items, err := blocks(b.Content)
	if err != nil {
		return nil, nil, invalidRequest("tool_result %s content is not valid", b.ToolID)
	}
	var parts, media []any
	textOnly := true
	for _, item := range items {
		switch item.Type {
		case "text":
			text, attached, err := t.attachMedia(item.Text, b, call, current)
			if err != nil {
				return nil, nil, err
			}
			media = append(media, attached...)
			parts = append(parts, textPart{"input_text", redactMedia(text)})
		case "image":
			part := imageInput(item)
			if _, ok := part.(imagePart); ok {
				textOnly = false
			}
			parts = append(parts, part)
		case "tool_reference":
			parts = append(parts, textPart{"input_text", "Tool loaded: " + item.ToolName})
		case "document":
			parts = append(parts, textPart{"input_text", documentText(item)})
		default:
			parts = append(parts, textPart{"input_text", "[" + item.Type + " omitted]"})
		}
	}
	prefix := ""
	if b.IsError {
		prefix = "ERROR: "
	}
	if len(parts) == 0 || len(parts) == 1 && parts[0] == (textPart{"input_text", ""}) {
		return prefix + "(no output)", media, nil
	}
	if textOnly {
		texts := make([]string, len(parts))
		for i, p := range parts {
			texts[i] = p.(textPart).Text
		}
		return prefix + strings.Join(texts, "\n"), media, nil
	}
	if prefix != "" {
		if first, ok := parts[0].(textPart); ok {
			parts[0] = textPart{"input_text", prefix + first.Text}
		} else {
			parts = append([]any{textPart{"input_text", prefix}}, parts...)
		}
	}
	return parts, media, nil
}

func (t *translator) attachMedia(text string, result, call block, current bool) (string, []any, error) {
	if result.IsError || t.expand == nil {
		return text, nil, nil
	}
	var media []any
	for _, attachment := range mediaAttachments(call, text) {
		var inputs []Object
		err := attachment.err
		if err == nil {
			inputs, err = t.expand(t.ctx, attachment.name, attachment.marker)
		}
		if err != nil {
			if current {
				return "", nil, &APIError{400, "invalid_request_error", "Media attachment unavailable: " + err.Error() + ". Run the media tool again."}
			}
			text = strings.ReplaceAll(text, attachment.marker, "Previous attachment unavailable.")
			continue
		}
		if len(inputs) > 0 {
			media = append(media, mediaParts(inputs)...)
			text = strings.ReplaceAll(text, attachment.marker, "Media attached below.")
		}
	}
	return text, media, nil
}

func mediaParts(inputs []Object) []any {
	var parts []any
	for _, input := range inputs {
		text, _ := input["text"].(string)
		url, _ := input["url"].(string)
		switch input["type"] {
		case "text":
			parts = append(parts, textPart{"input_text", text})
		case "image":
			parts = append(parts, imagePart{"input_image", url})
		case "audio":
			parts = append(parts, audioPart{"input_audio", url})
		}
	}
	return parts
}
