package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strings"
	"time"
)

func gateway(upstream *url.URL, translate func(context.Context, Request) (Turn, error), generate Generate) http.Handler {
	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(upstream) },
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			gatewayFailure(w, &APIError{502, "api_error", "Anthropic request failed"})
		},
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !gatewayLocal(r) {
			gatewayFailure(w, &APIError{403, "permission_error", "Local clients only"})
			return
		}
		endpoint := path.Clean(r.URL.Path)
		if r.Method == http.MethodGet && (endpoint == "/v1/models" || endpoint == "/v1/models/"+astra) {
			model := Object{"type": "model", "id": astra, "display_name": "GPT-6.3 Astra", "created_at": "1970-01-01T00:00:00Z", "lifecycle": "active"}
			if endpoint == "/v1/models" {
				model = Object{"data": []Object{model}, "first_id": astra, "last_id": astra, "has_more": false}
			}
			gatewayJSON(w, 200, model)
			return
		}
		if endpoint != "/v1/messages" && endpoint != "/v1/messages/count_tokens" {
			proxy.ServeHTTP(w, r)
			return
		}
		if r.Method != http.MethodPost {
			gatewayFailure(w, &APIError{405, "invalid_request_error", "Expected POST"})
			return
		}
		body, err := io.ReadAll(r.Body)
		var route struct{ Model string }
		if err != nil || json.Unmarshal(body, &route) != nil || route.Model == "" {
			gatewayFailure(w, &APIError{400, "invalid_request_error", "Expected JSON with a model"})
			return
		}
		if strings.HasPrefix(route.Model, "claude-") {
			r.Body = io.NopCloser(bytes.NewReader(body))
			proxy.ServeHTTP(w, r)
			return
		}
		if route.Model != astra {
			gatewayFailure(w, &APIError{404, "not_found_error", "Unknown model"})
			return
		}
		var req Request
		if json.Unmarshal(body, &req) != nil {
			gatewayFailure(w, &APIError{400, "invalid_request_error", "Invalid Messages request"})
			return
		}
		if endpoint == "/v1/messages/count_tokens" {
			gatewayJSON(w, 200, Object{"input_tokens": estimateTokens(req, len(body))})
			return
		}
		turn, err := translate(r.Context(), req)
		if err != nil {
			gatewayFailure(w, gatewayAPIError(err, &APIError{400, "invalid_request_error", "Invalid Messages request"}))
			return
		}
		response := gatewayResponse{inputTokens: estimateTokens(req, len(body)), w: w, stream: req.Stream, id: "msg_" + rand.Text(), reason: "end_turn", content: []Object{}}
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		if err := response.generate(r.Context(), generate, turn, ticker.C); err != nil {
			apiErr := gatewayAPIError(err, &APIError{502, "api_error", "Generation failed"})
			if response.started {
				response.send("error", gatewayErrorBody(apiErr))
			} else {
				gatewayFailure(w, apiErr)
			}
			return
		}
		response.finish()
	})
}

func gatewayLocal(r *http.Request) bool {
	remote, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || !net.ParseIP(remote).IsLoopback() || r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "" {
		return false
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.EqualFold(host, "localhost") || net.ParseIP(strings.Trim(host, "[]")).IsLoopback()
}

func gatewayAPIError(err error, fallback *APIError) *APIError {
	var e *APIError
	if errors.As(err, &e) {
		return e
	}
	return fallback
}

func gatewayErrorBody(err *APIError) Object {
	return Object{"type": "error", "error": Object{"type": err.Kind, "message": err.Message}}
}

func gatewayFailure(w http.ResponseWriter, err *APIError) {
	gatewayJSON(w, err.Status, gatewayErrorBody(err))
}

func gatewayJSON(w http.ResponseWriter, status int, body Object) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

type gatewayResponse struct {
	w            http.ResponseWriter
	stream       bool
	started      bool
	id           string
	reason       string
	content      []Object
	index        int
	text         strings.Builder
	textOpen     bool
	inputTokens  int
	outputTokens int
	outputBytes  int
}

func (s *gatewayResponse) usage() Object {
	return Object{"input_tokens": s.inputTokens, "output_tokens": s.outputTokens}
}

func (s *gatewayResponse) message(reason any) Object {
	return Object{"type": "message", "id": s.id, "model": astra, "role": "assistant", "content": s.content, "stop_reason": reason, "stop_sequence": nil, "usage": s.usage()}
}

func (s *gatewayResponse) send(name string, event Object) error {
	event["type"] = name
	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", name, data); err != nil {
		return err
	}
	return http.NewResponseController(s.w).Flush()
}

func (s *gatewayResponse) start() error {
	if !s.stream || s.started {
		return nil
	}
	s.started = true
	s.w.Header().Set("Content-Type", "text/event-stream")
	s.w.Header().Set("Cache-Control", "no-cache")
	return s.send("message_start", Object{"message": s.message(nil)})
}

func (s *gatewayResponse) stopBlock() error {
	if s.stream {
		if err := s.send("content_block_stop", Object{"index": s.index}); err != nil {
			return err
		}
	}
	s.index++
	return nil
}

func (s *gatewayResponse) closeText() error {
	if !s.textOpen {
		return nil
	}
	if !s.stream {
		s.content = append(s.content, Object{"type": "text", "text": s.text.String()})
		s.text.Reset()
	}
	s.textOpen = false
	return s.stopBlock()
}

func (s *gatewayResponse) emit(e Event) error {
	e.ToolName = strings.TrimPrefix(e.ToolName, "client_")
	if e.InputTokens != 0 {
		s.inputTokens = e.InputTokens
	}
	if e.OutputTokens != 0 {
		s.outputTokens = e.OutputTokens
	}
	if e.Text == "" && e.ToolID == "" && e.ToolName == "" {
		return nil
	}
	if e.Text != "" {
		s.outputBytes += len(e.Text)
		return s.writeText(e.Text)
	}
	if s.outputTokens == 0 {
		s.outputTokens = (s.outputBytes + len(e.Arguments) + len(e.ToolName) + 3) / 4
	}
	return s.writeTool(e)
}

func (s *gatewayResponse) writeText(text string) error {
	if err := s.start(); err != nil {
		return err
	}

	if s.stream && !s.textOpen {
		if err := s.send("content_block_start", Object{"index": s.index, "content_block": Object{"type": "text", "text": ""}}); err != nil {
			return err
		}
	}
	s.textOpen = true
	if s.stream {
		return s.send("content_block_delta", Object{"index": s.index, "delta": Object{"type": "text_delta", "text": text}})
	}
	s.text.WriteString(text)
	return nil
}

func (s *gatewayResponse) writeTool(e Event) error {
	var input map[string]json.RawMessage
	if e.ToolID == "" || e.ToolName == "" || json.Unmarshal(e.Arguments, &input) != nil || input == nil {
		return &APIError{502, "api_error", "Invalid tool call"}
	}
	if err := s.start(); err != nil {
		return err
	}
	if err := s.closeText(); err != nil {
		return err
	}
	s.reason = "tool_use"
	tool := Object{"type": "tool_use", "name": e.ToolName, "id": e.ToolID, "input": Object{}}
	if s.stream {
		if err := s.send("content_block_start", Object{"index": s.index, "content_block": tool}); err != nil {
			return err
		}
		if err := s.send("content_block_delta", Object{"index": s.index, "delta": Object{"type": "input_json_delta", "partial_json": string(e.Arguments)}}); err != nil {
			return err
		}
	} else {
		tool["input"] = e.Arguments
		s.content = append(s.content, tool)
	}
	return s.stopBlock()
}

func (s *gatewayResponse) finish() {
	if s.start() != nil || s.closeText() != nil {
		return
	}
	if !s.stream {
		gatewayJSON(s.w, 200, s.message(s.reason))
		return
	}
	if s.send("message_delta", Object{"delta": Object{"stop_reason": s.reason, "stop_sequence": nil}, "usage": s.usage()}) != nil {
		return
	}
	s.send("message_stop", Object{})
}

func (s *gatewayResponse) generate(ctx context.Context, gen Generate, turn Turn, ticks <-chan time.Time) error {
	if !s.stream {
		return gen(ctx, turn, s.emit)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	events := make(chan Event)
	done := make(chan error, 1)
	go func() {
		done <- gen(ctx, turn, func(e Event) error {
			select {
			case events <- e:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-done:
			return err
		case e := <-events:
			if err := s.emit(e); err != nil {
				return err
			}
		case <-ticks:
			if err := s.start(); err != nil {
				return err
			}
			if err := s.send("ping", Object{}); err != nil {
				return err
			}
		}
	}
}
