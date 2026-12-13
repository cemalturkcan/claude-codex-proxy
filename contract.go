package main

import (
	"bytes"
	"encoding/json"
)

type Object = map[string]any

type Request struct {
	Model        string          `json:"model"`
	System       json.RawMessage `json:"system"`
	Messages     []Message       `json:"messages"`
	Tools        []Tool          `json:"tools"`
	ToolChoice   *ToolChoice     `json:"tool_choice"`
	OutputConfig OutputConfig    `json:"output_config"`
	Stream       bool            `json:"stream"`
	Thread       *Thread         `json:"thread"`
}

type Message struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type Tool struct {
	Type         string          `json:"type"`
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	Schema       json.RawMessage `json:"input_schema"`
	DeferLoading bool            `json:"defer_loading"`
}

type ToolChoice struct {
	Type string `json:"type"`
}

type OutputConfig struct {
	Effort json.RawMessage `json:"effort"`
	Format *struct {
		Type   string          `json:"type"`
		Schema json.RawMessage `json:"schema"`
	} `json:"format"`
}

type Thread struct {
	Type string `json:"type"`
}

type APIError struct {
	Status  int
	Kind    string
	Message string
}

func (e *APIError) Error() string { return e.Message }

func encodeJSON(v any) []byte {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		panic(err)
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

func compactJSON(raw json.RawMessage) (json.RawMessage, bool) {
	var buf bytes.Buffer
	if json.Compact(&buf, raw) != nil {
		return nil, false
	}
	return buf.Bytes(), true
}

type exactFields map[string]json.RawMessage

func exactObject(raw []byte) (exactFields, bool) {
	members, err := parseJSONObject(raw)
	if err != nil {
		return nil, false
	}
	fields := exactFields{}
	for _, m := range members {
		fields[m.Key] = m.Value
	}
	return fields, true
}

func (f exactFields) decode(key string, target any) bool {
	raw, ok := f[key]
	return !ok || json.Unmarshal(raw, target) == nil
}
