package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

type mediaExpander func(context.Context, string, string) ([]Object, error)

type block struct {
	Tool     Tool            `json:"tool"`
	Type     string          `json:"type"`
	Text     string          `json:"text"`
	Name     string          `json:"name"`
	ToolName string          `json:"tool_name"`
	ID       string          `json:"id"`
	ToolID   string          `json:"tool_use_id"`
	Input    json.RawMessage `json:"input"`
	Content  json.RawMessage `json:"content"`
	IsError  bool            `json:"is_error"`
	Source   struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
	} `json:"source"`
}

func blocks(raw json.RawMessage) ([]block, error) {
	if len(raw) == 0 {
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

func (b block) imageURL() (string, error) {
	switch b.Source.Type {
	case "base64":
		if strings.HasPrefix(b.Source.MediaType, "image/") && b.Source.Data != "" {
			return "data:" + b.Source.MediaType + ";base64," + b.Source.Data, nil
		}
	case "url":
		return "", &APIError{400, "invalid_request_error", "Astra requires base64 image data. Remote image URLs are unsupported."}
	}
	return "", errors.New("invalid image source")
}

func translate(ctx context.Context, req Request, expand mediaExpander) (Turn, error) {
	var turn Turn
	system, err := blocks(req.System)
	if err != nil {
		return turn, err
	}
	var instructions []string
	for _, s := range system {
		if s.Type != "text" {
			return turn, errors.New("unsupported system block")
		}
		instructions = append(instructions, s.Text)
	}
	instructions = append(instructions, "Use only the provided client functions for tools. Call them directly by name. Do not use internal tools or search for deferred functions.")
	choice, _ := req.ToolChoice["type"].(string)
	toolIndex := map[string]int{}
	addTool := func(tool Tool) {
		if tool.Schema == nil || choice == "none" || choice == "tool" && tool.Name != req.ToolChoice["name"] {
			return
		}
		entry := Object{"type": "function", "name": clientToolName(tool.Name), "description": tool.Description, "inputSchema": tool.Schema}
		if i, ok := toolIndex[tool.Name]; ok {
			turn.Tools[i] = entry
			return
		}
		toolIndex[tool.Name] = len(turn.Tools)
		turn.Tools = append(turn.Tools, entry)
	}
	for _, tool := range req.Tools {
		addTool(tool)
	}
	turn.Effort, _ = req.OutputConfig["effort"].(string)
	switch turn.Effort {
	case "low", "medium", "high", "xhigh", "max":
	case "":
		if req.Thinking["type"] == "disabled" {
			turn.Effort = "low"
		} else {
			turn.Effort = "medium"
		}
	default:
		return turn, errors.New("unsupported reasoning effort")
	}
	if format, ok := req.OutputConfig["format"].(Object); ok && format["type"] == "json_schema" {
		turn.OutputSchema, _ = format["schema"].(Object)
	}
	calls := map[string]block{}
	for i, msg := range req.Messages {
		items, err := blocks(msg.Content)
		if err != nil {
			return turn, err
		}
		role := msg.Role
		switch role {
		case "system":
			role = "developer"
		case "user", "assistant":
		default:
			return turn, errors.New("unsupported role")
		}
		current := i == len(req.Messages)-1 && role == "user"
		var parts []Object
		flush := func() {
			if len(parts) > 0 {
				turn.History = append(turn.History, Object{"type": "message", "role": role, "content": parts})
				parts = nil
			}
		}
		for _, b := range items {
			switch b.Type {
			case "text":
				if b.Text == "" {
					continue
				}
				if current {
					turn.Input = append(turn.Input, Object{"type": "text", "text": b.Text})
					continue
				}
				kind := "input_text"
				if role == "assistant" {
					kind = "output_text"
				}
				parts = append(parts, Object{"type": kind, "text": b.Text})
			case "image":
				uri, err := b.imageURL()
				if err != nil {
					return turn, err
				}
				if current {
					turn.Input = append(turn.Input, Object{"type": "image", "url": uri})
				} else {
					parts = append(parts, Object{"type": "input_image", "image_url": uri})
				}
			case "tool_use", "server_tool_use":
				if role != "assistant" || b.ID == "" || b.Name == "" || calls[b.ID].Name != "" {
					return turn, errors.New("invalid tool call")
				}
				flush()
				calls[b.ID] = b
				turn.History = append(turn.History, Object{"type": "function_call", "call_id": b.ID, "name": clientToolName(b.Name), "arguments": redactMedia(string(b.Input))})
			case "web_search_tool_result", "tool_search_tool_result", "web_fetch_tool_result", "code_execution_tool_result", "bash_code_execution_tool_result", "text_editor_code_execution_tool_result":
				if role != "assistant" || calls[b.ToolID].Name == "" {
					return turn, errors.New("unmatched server tool result")
				}
				flush()
				delete(calls, b.ToolID)
				turn.History = append(turn.History, Object{"type": "function_call_output", "call_id": b.ToolID, "output": redactMedia(serverOutput(b.Content))})
			case "tool_result":
				flush()
				call := calls[b.ToolID]
				if call.Name == "" || role != "user" {
					return turn, errors.New("unmatched tool result")
				}
				delete(calls, b.ToolID)
				output, media, err := toolResult(ctx, b, call, current, expand)
				if err != nil {
					return turn, err
				}
				turn.History = append(turn.History, Object{"type": "function_call_output", "call_id": b.ToolID, "output": output})
				if current {
					turn.Input = append(turn.Input, media...)
				} else {
					for _, input := range media {
						switch input["type"] {
						case "text":
							parts = append(parts, Object{"type": "input_text", "text": input["text"]})
						case "image":
							parts = append(parts, Object{"type": "input_image", "image_url": input["url"]})
						case "audio":
							parts = append(parts, Object{"type": "input_audio", "audio_url": input["url"]})
						}
					}
				}
			case "tool_addition":
				if role != "developer" {
					return turn, errors.New("invalid tool addition")
				}
				addTool(b.Tool)
			case "thinking", "redacted_thinking":
			default:
				return turn, fmt.Errorf("unsupported content block %q", b.Type)
			}
		}
		flush()
	}
	if choice == "tool" || choice == "any" {
		if len(turn.Tools) == 0 {
			return turn, errors.New("requested tool unavailable")
		}
		instructions = append(instructions, "You must call one of the provided functions.")
	}
	if req.MaxTokens > 0 {
		instructions = append(instructions, fmt.Sprintf("Limit the response to %d output tokens.", req.MaxTokens))
	}
	if _, codeMode := toolIndex["REPL"]; !codeMode {
		instructions = append(instructions, "Claude MCP tool names starting with mcp__ are exposed here as client_mcp__. Use that prefix when calling them.")
	}
	for _, tool := range []string{"mcp__astra-media__listen", "mcp__astra-media__watch"} {
		if i, ok := toolIndex[tool]; ok {
			entry := turn.Tools[i]
			entry["deferLoading"] = false
			action := "audio recordings"
			if tool == "mcp__astra-media__watch" {
				action = "videos"
			}
			instructions = append(instructions, fmt.Sprintf("For local %s call %s directly with the absolute path. It returns the media in the next turn. Do not use Bash or Read for media.", action, entry["name"]))
		}
	}
	var mediaTools, otherTools []Object
	for _, entry := range turn.Tools {
		if entry["deferLoading"] == false {
			mediaTools = append(mediaTools, entry)
		} else {
			otherTools = append(otherTools, entry)
		}
	}
	turn.Tools = append(mediaTools, otherTools...)
	turn.Instructions = strings.Join(instructions, "\n\n")
	if len(req.Messages) == 0 || len(turn.Input) == 0 && len(turn.History) == 0 {
		return turn, errors.New("empty conversation")
	}
	if len(turn.Input) == 0 {
		turn.Input = []Object{{"type": "text", "text": "Continue from the preceding conversation and tool results."}}
	}
	return turn, nil
}

func toolResult(ctx context.Context, b, call block, current bool, expand mediaExpander) ([]Object, []Object, error) {
	items, err := blocks(b.Content)
	if err != nil {
		return nil, nil, err
	}
	var output, media []Object
	if b.IsError {
		output = append(output, Object{"type": "input_text", "text": "Tool execution failed."})
	}
	for _, item := range items {
		switch item.Type {
		case "text":
			text := item.Text
			if !b.IsError {
				for _, attachment := range mediaAttachments(call, text) {
					var inputs []Object
					err := attachment.err
					if err == nil {
						inputs, err = expand(ctx, attachment.name, attachment.marker)
					}
					if err != nil {
						if current {
							return nil, nil, &APIError{400, "invalid_request_error", "Media attachment unavailable: " + err.Error() + ". Run the media tool again."}
						}
						text = strings.ReplaceAll(text, attachment.marker, "Previous attachment unavailable.")
						continue
					}
					if len(inputs) > 0 {
						media = append(media, inputs...)
						text = strings.ReplaceAll(text, attachment.marker, "Media attachment provided with the tool result.")
					}
				}
			}
			output = append(output, Object{"type": "input_text", "text": redactMedia(text)})
		case "image":
			uri, err := item.imageURL()
			if err != nil {
				return nil, nil, err
			}
			output = append(output, Object{"type": "input_image", "image_url": uri})
		case "tool_reference":
			output = append(output, Object{"type": "input_text", "text": "Available tool: " + clientToolName(item.ToolName)})
		default:
			return nil, nil, errors.New("unsupported tool output")
		}
	}
	if len(output) == 0 {
		output = []Object{{"type": "input_text", "text": "No output."}}
	}
	return output, media, nil
}

func clientToolName(name string) string {
	if name == "mcp" || strings.HasPrefix(name, "mcp__") || strings.HasPrefix(name, "client_") {
		return "client_" + name
	}
	return name
}

func serverOutput(raw json.RawMessage) string {
	var results []struct{ Title, URL string }
	var lines []string
	if json.Unmarshal(raw, &results) == nil {
		for _, r := range results {
			lines = append(lines, strings.TrimSpace(r.Title+" "+r.URL))
		}
	} else {
		var data struct {
			URL, Stdout, Stderr string
			Code                string  `json:"error_code"`
			References          []block `json:"tool_references"`
		}
		if json.Unmarshal(raw, &data) == nil {
			for _, v := range []string{data.Code, data.URL, data.Stdout, data.Stderr} {
				if v != "" {
					lines = append(lines, v)
				}
			}
			for _, r := range data.References {
				lines = append(lines, clientToolName(r.ToolName))
			}
		}
	}
	if len(lines) == 0 {
		return "No public results."
	}
	return strings.Join(lines, "\n")
}
