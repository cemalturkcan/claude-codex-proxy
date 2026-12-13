package main

import (
	"context"
	"encoding/json"
)

const astra = "gpt-6.3-astra"

type Object = map[string]any

type Request struct {
	Model        string          `json:"model"`
	System       json.RawMessage `json:"system"`
	Messages     []Message       `json:"messages"`
	Tools        []Tool          `json:"tools"`
	ToolChoice   Object          `json:"tool_choice"`
	OutputConfig Object          `json:"output_config"`
	Thinking     Object          `json:"thinking"`
	MaxTokens    int             `json:"max_tokens"`
	Stream       bool            `json:"stream"`
}

type Message struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type Tool struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Schema      Object `json:"input_schema"`
}

type Turn struct {
	Instructions string
	History      []Object
	Input        []Object
	Tools        []Object
	Effort       string
	OutputSchema Object
}

type Event struct {
	Text         string
	ToolID       string
	ToolName     string
	Arguments    json.RawMessage
	InputTokens  int
	OutputTokens int
}

type Generate func(context.Context, Turn, func(Event) error) error

type APIError struct {
	Status  int
	Kind    string
	Message string
}

func (e *APIError) Error() string { return e.Message }
