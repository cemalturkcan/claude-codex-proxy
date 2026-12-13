package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
)

const maxContextTokens = 828400

var (
	errIdle             = errors.New("backend stream idle")
	errStreamCut        = errors.New("backend stream cut")
	errModelsUnreadable = &APIError{500, "api_error", "Astra model list could not be read."}
	errEOF              = &APIError{500, "api_error", "stream closed before response.completed"}
	errIdleStream       = &APIError{500, "api_error", "Astra stream was idle for too long."}
	errCutStream        = &APIError{500, "api_error", "Astra stream was cut."}
	errInterrupted      = &APIError{500, "api_error", "Astra stopped before finishing the response (interrupted)."}
	errToolArguments    = &APIError{500, "api_error", "Astra returned invalid tool arguments."}
	errContradiction    = unusable("final text contradicts streamed text")
	errContinuations    = unusable(fmt.Sprintf("more than %d continuations", maxContinuations))

	terminalEventCodes = []string{
		"usage_not_included", "insufficient_quota", "credit_balance_exhausted", "organization_usage_limit_exceeded",
		"api_key_spend_limit_exceeded", "project_spend_limit_exceeded", "organization_spend_limit_exceeded", "budget_reached",
		"server_is_overloaded", "policy_capacity_unavailable", "flex_unavailable", "context_length_exceeded",
		"invalid_prompt", "cyber_policy", "bio_policy", "content_policy_violation", "misalignment_policy_violation",
		"audio_too_large", "audio_too_short", "invalid_audio", "invalid_audio_data", "invalid_audio_format", "missing_audio_sample_rate",
		"model_not_found", "invalid_workspace_selected", "codex_workspace_access_denied", "access_program_not_enabled",
		"invalid_access_program", "unsupported_access_program", "inference_hook_denied", "request_authorization_denied",
	}
	policyCodes = []string{"invalid_prompt", "cyber_policy", "bio_policy", "content_policy_violation", "misalignment_policy_violation"}
	knownCodes  = append(append([]string{}, terminalEventCodes...),
		"usage_limit_reached", "slow_down", "rate_limit_exceeded", "validation_error", "server_error", "unsupported_value", "invalid_request_error")
)

func unusable(reason string) *APIError {
	return &APIError{400, "invalid_request_error", "Astra returned an unusable response (" + reason + ")."}
}

func declined(code string) *APIError {
	return &APIError{400, "invalid_request_error", "Astra declined this request (" + code + ")."}
}

func overflow(estimate int) *APIError {
	n := max(estimate, maxContextTokens+maxContextTokens/20)
	return &APIError{400, "invalid_request_error", fmt.Sprintf("prompt is too long: %d tokens > %d maximum", n, maxContextTokens)}
}

type backendFailure struct {
	status int
	code   string
}

func (f *backendFailure) Error() string { return f.shown() }

func (f *backendFailure) shown() string {
	if slices.Contains(knownCodes, f.code) {
		return f.code
	}
	if f.status != 0 {
		return fmt.Sprintf("http %d", f.status)
	}
	return "unknown"
}

func readHTTPFailure(resp *http.Response) *backendFailure {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	var envelope struct {
		Error  json.RawMessage `json:"error"`
		Detail struct {
			Code string `json:"code"`
		} `json:"detail"`
	}
	json.Unmarshal(data, &envelope)
	code := errorCode(envelope.Error)
	if code == "" {
		code = strings.ToLower(envelope.Detail.Code)
	}
	return &backendFailure{status: resp.StatusCode, code: code}
}

func errorCode(raw json.RawMessage) string {
	var body struct {
		Code json.RawMessage `json:"code"`
		Type json.RawMessage `json:"type"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return ""
	}
	for _, field := range []json.RawMessage{body.Code, body.Type} {
		var text string
		if json.Unmarshal(field, &text) == nil && text != "" {
			return strings.ToLower(text)
		}
	}
	return ""
}

func transportFailure(err error) error {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr
	}
	return errStreamCut
}

func refreshesModels(f *backendFailure) bool {
	return (f.status == http.StatusBadRequest || f.status == http.StatusNotFound) &&
		f.code != "context_length_exceeded" && !slices.Contains(policyCodes, f.code)
}

func classify(err error, estimate int) *APIError {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr
	}
	var failure *backendFailure
	switch {
	case errors.As(err, &failure):
		if failure.code == "context_length_exceeded" || failure.status == http.StatusRequestEntityTooLarge {
			return overflow(estimate)
		}
		return &APIError{500, "api_error", "Astra backend request failed (" + failure.shown() + ")."}
	case errors.Is(err, errIdle):
		return errIdleStream
	}
	return errCutStream
}
