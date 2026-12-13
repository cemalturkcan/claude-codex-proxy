package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
)

type mediaRequestParams struct {
	ProtocolVersion string
	Name            string
	Arguments       struct {
		Path  string
		Start json.RawMessage
	}
}

func (p mediaRequestParams) start() (int, bool) {
	start := 0
	raw := p.Arguments.Start
	if raw == nil {
		return start, true
	}
	return start, string(raw) != "null" && json.Unmarshal(raw, &start) == nil
}

func serveMCP(in io.Reader, out io.Writer) error {
	reader, encoder := bufio.NewReader(in), json.NewEncoder(out)
	for {
		line, err := reader.ReadBytes('\n')
		if response := handleMediaRPC(bytes.TrimSpace(line)); response != nil {
			if writeErr := encoder.Encode(response); writeErr != nil {
				return writeErr
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func handleMediaRPC(line []byte) Object {
	if len(line) == 0 {
		return nil
	}
	var request struct {
		JSONRPC string
		ID      json.RawMessage
		Method  string
		Params  json.RawMessage
	}
	failure := func(id json.RawMessage, code int, message string) Object {
		return Object{"jsonrpc": "2.0", "id": id, "error": Object{"code": code, "message": message}}
	}
	if !json.Valid(line) {
		return failure(nil, -32700, "Parse error")
	}
	if json.Unmarshal(line, &request) != nil || request.JSONRPC != "2.0" || request.Method == "" {
		return failure(nil, -32600, "Invalid request")
	}
	if request.ID == nil {
		return nil
	}
	var params mediaRequestParams
	if request.Params != nil && json.Unmarshal(request.Params, &params) != nil {
		return failure(request.ID, -32602, "Invalid params")
	}
	if _, ok := params.start(); !ok {
		return failure(request.ID, -32602, "Invalid params")
	}
	result, known := mediaRPC(request.Method, params)
	if !known {
		return failure(request.ID, -32601, "Method not found")
	}
	return Object{"jsonrpc": "2.0", "id": request.ID, "result": result}
}

const astraOnlyNote = "Only GPT-6.3 Astra can hear or see this reference; other models receive only this text."

func mediaRPC(method string, params mediaRequestParams) (Object, bool) {
	switch method {
	case "initialize":
		version := params.ProtocolVersion
		switch version {
		case "2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25":
		default:
			version = "2025-11-25"
		}
		return Object{"protocolVersion": version, "capabilities": Object{"tools": Object{}}, "serverInfo": Object{"name": "astra-media", "version": "1.0.0"}}, true
	case "ping":
		return Object{}, true
	case "tools/list":
		schema := Object{"type": "object", "properties": Object{
			"path":  Object{"type": "string", "description": "Local media file path"},
			"start": Object{"type": "integer", "minimum": 0, "description": "Second to take the audio from (default 0)"},
		}, "required": []string{"path"}, "additionalProperties": false}
		return Object{"tools": []Object{
			{"name": "listen", "description": "Give GPT-6.3 Astra a local audio recording. Only Astra can hear it; any other model gets an opaque reference, so hand the file to an Astra agent instead.", "inputSchema": schema},
			{"name": "watch", "description": "Give GPT-6.3 Astra timestamped frames and sound from a local video. Only Astra can see and hear it; any other model gets an opaque reference, so hand the file to an Astra agent instead.", "inputSchema": schema},
		}}, true
	case "tools/call":
		start, _ := params.start()
		marker, err := markMedia(context.Background(), params.Name, params.Arguments.Path, start)
		text := marker + "\n" + astraOnlyNote
		if err != nil {
			text = err.Error()
		}
		return Object{"isError": err != nil, "content": []Object{{"type": "text", "text": text}}}, true
	}
	return nil, false
}
