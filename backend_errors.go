package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	maxContextTokens = 828400
	usageLimitWait   = time.Minute
	staleResetWait   = 30 * time.Second
	rateLimitWait    = time.Minute
	slowDownWait     = 30 * time.Second
	maxRetryWait     = 24 * time.Hour
)

var (
	errIdle             = errors.New("backend stream idle")
	errStreamCut        = errors.New("backend stream cut")
	errModelsUnreadable = &APIError{500, "api_error", "Astra model list could not be read."}
	errEOF              = &APIError{500, "api_error", "stream closed before response.completed"}
	errIdleStream       = &APIError{500, "api_error", "Astra stream was idle for too long."}
	errCutStream        = &APIError{500, "api_error", "Astra stream was cut."}
	errInterrupted      = &APIError{500, "api_error", "Astra stopped before finishing the response (interrupted)."}
	errToolArguments    = &APIError{500, "api_error", "Astra returned invalid tool arguments."}
	errBadCompletion    = &APIError{500, "api_error", "Astra returned a malformed response.completed event."}
	errBadTerminal      = &APIError{500, "api_error", "Astra returned a malformed terminal event."}
	errUnreadableItem   = &APIError{500, "api_error", "Astra returned an unreadable output item."}
	errContradiction    = unusable("final text contradicts streamed text")
	errContinuations    = unusable(fmt.Sprintf("more than %d continuations", maxContinuations))
	errNoCodexAccess    = &APIError{400, "invalid_request_error", "This ChatGPT plan has no Codex access."}

	quotaCodes = []string{"insufficient_quota", "credit_balance_exhausted", "organization_usage_limit_exceeded",
		"api_key_spend_limit_exceeded", "project_spend_limit_exceeded", "organization_spend_limit_exceeded", "budget_reached"}
	overloadCodes      = []string{"server_is_overloaded", "policy_capacity_unavailable", "flex_unavailable"}
	slowDownCodes      = []string{"slow_down", "rate_limit_exceeded"}
	policyCodes        = []string{"invalid_prompt", "cyber_policy", "bio_policy", "content_policy_violation", "misalignment_policy_violation"}
	audioCodes         = []string{"audio_too_large", "audio_too_short", "invalid_audio", "invalid_audio_data", "invalid_audio_format", "missing_audio_sample_rate"}
	deniedCodes        = []string{"invalid_workspace_selected", "codex_workspace_access_denied", "access_program_not_enabled", "invalid_access_program", "unsupported_access_program", "inference_hook_denied", "request_authorization_denied"}
	terminalEventCodes = slices.Concat([]string{"usage_not_included", "context_length_exceeded", "model_not_found"},
		quotaCodes, overloadCodes, policyCodes, audioCodes, deniedCodes)
	knownCodes = slices.Concat(terminalEventCodes, slowDownCodes,
		[]string{"usage_limit_reached", "validation_error", "server_error", "unsupported_value", "invalid_request_error"})

	retryHint = regexp.MustCompile(`(?i)try again in\s*(\d+(?:\.\d+)?)\s*(s|ms|seconds?)`)
	toolParam = regexp.MustCompile(`^(?:input\[(\d+)\]\.)?tools\[(\d+)\](?:\.tools\[(\d+)\])?`)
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

func modelUnavailable(slug string) *APIError {
	return &APIError{404, "not_found_error", "Model " + slug + " is not available for this ChatGPT account."}
}

func usageLimited(until time.Time) failureReply {
	reply := failureReply{
		APIError: &APIError{400, "invalid_request_error", "Astra usage limit reached until " + until.UTC().Format(time.RFC3339) + "."},
		header:   http.Header{},
		limit:    until,
	}
	reply.header.Set("x-astra-limit-reset", strconv.FormatInt(until.Unix(), 10))
	return reply
}

type failureSource int

const (
	fromHTTP failureSource = iota
	fromFailed
	fromEvent
)

type backendFailure struct {
	source     failureSource
	status     int
	codes      []string
	resetsAt   *int64
	retryAfter string
	errorRetry string
	hint       time.Duration
	param      string
	tool       string
}

func (f *backendFailure) Error() string { return "backend failure " + f.shown("unknown") }

func (f *backendFailure) has(list ...string) string {
	for _, code := range f.codes {
		if slices.Contains(list, code) {
			return code
		}
	}
	return ""
}

func (f *backendFailure) shown(fallback string) string {
	if code := f.has(knownCodes...); code != "" {
		return code
	}
	return fallback
}

func (f *backendFailure) statusOr(fallback string) string {
	if f.status != 0 {
		return fmt.Sprintf("http %d", f.status)
	}
	return fallback
}

func (f *backendFailure) at(statuses ...int) bool {
	if f.source != fromHTTP {
		return true
	}
	return slices.Contains(statuses, f.status)
}

func readWireError(source failureSource, raw json.RawMessage) *backendFailure {
	f := &backendFailure{source: source}
	body, ok := exactObject(raw)
	if !ok {
		return f
	}
	f.addCode(body["code"])
	f.addCode(body["type"])
	body.decode("resets_at", &f.resetsAt)
	f.param, _ = textOf(body["param"])
	var headers map[string]json.RawMessage
	if body.decode("headers", &headers) {
		for name, value := range headers {
			if strings.EqualFold(name, "retry-after") {
				f.errorRetry = headerText(value)
			}
		}
	}
	if message, ok := textOf(body["message"]); ok {
		f.hint = hintDelay(message)
	}
	return f
}

func (f *backendFailure) addCode(raw json.RawMessage) {
	if text, ok := textOf(raw); ok && text != "" {
		f.codes = append(f.codes, strings.ToLower(text))
	}
}

func textOf(raw json.RawMessage) (string, bool) {
	var text string
	return text, json.Unmarshal(raw, &text) == nil
}

func headerText(raw json.RawMessage) string {
	if text, ok := textOf(raw); ok {
		return text
	}
	var values []string
	if json.Unmarshal(raw, &values) == nil && len(values) > 0 {
		return values[0]
	}
	return ""
}

func hintDelay(message string) time.Duration {
	match := retryHint.FindStringSubmatch(message)
	if match == nil {
		return 0
	}
	value, err := strconv.ParseFloat(match[1], 64)
	if err != nil {
		return 0
	}
	if strings.EqualFold(match[2], "ms") {
		value /= 1000
	}
	return seconds(value)
}

func seconds(value float64) time.Duration {
	if value <= 0 || math.IsNaN(value) {
		return 0
	}
	return time.Duration(min(value, maxRetryWait.Seconds()) * float64(time.Second))
}

func retryAfterDelay(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if n, err := strconv.ParseFloat(value, 64); err == nil {
		return seconds(n)
	}
	if at, err := http.ParseTime(value); err == nil {
		return seconds(at.Sub(now).Seconds())
	}
	return 0
}

func readHTTPFailure(resp *http.Response) *backendFailure {
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	var envelope struct {
		Error  json.RawMessage `json:"error"`
		Detail struct {
			Code json.RawMessage `json:"code"`
		} `json:"detail"`
	}
	json.Unmarshal(data, &envelope)
	f := readWireError(fromHTTP, envelope.Error)
	f.status = resp.StatusCode
	f.retryAfter = resp.Header.Get("Retry-After")
	f.addCode(envelope.Detail.Code)
	f.addCode(headerErrorCode(resp.Header.Get("X-Error-Json")))
	return f
}

func headerErrorCode(encoded string) json.RawMessage {
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil
	}
	var body struct {
		Error struct {
			Code json.RawMessage `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(decoded, &body) != nil {
		return nil
	}
	return body.Error.Code
}

func transportFailure(err error) error {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr
	}
	return errStreamCut
}

func refreshesModels(f *backendFailure) bool {
	return f.source == fromHTTP && (f.status == http.StatusBadRequest || f.status == http.StatusNotFound) &&
		f.has("context_length_exceeded") == "" && f.has(policyCodes...) == ""
}

func (f *backendFailure) nameTool(body []byte) {
	match := toolParam.FindStringSubmatch(f.param)
	if match == nil {
		return
	}
	var sent struct {
		Input []json.RawMessage `json:"input"`
		Tools []json.RawMessage `json:"tools"`
	}
	if json.Unmarshal(body, &sent) != nil {
		return
	}
	tools := sent.Tools
	if match[1] != "" {
		item, ok := element(sent.Input, match[1])
		if !ok {
			return
		}
		tools = toolsOf(item)
	}
	tool, ok := element(tools, match[2])
	if ok && match[3] != "" {
		tool, ok = element(toolsOf(tool), match[3])
	}
	var named struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if ok && json.Unmarshal(tool, &named) == nil && named.Type == "function" && toolNamePattern.MatchString(named.Name) {
		f.tool = named.Name
	}
}

func element(list []json.RawMessage, index string) (json.RawMessage, bool) {
	i, err := strconv.Atoi(index)
	if err != nil || i < 0 || i >= len(list) {
		return nil, false
	}
	return list[i], true
}

func toolsOf(raw json.RawMessage) []json.RawMessage {
	var holder struct {
		Tools []json.RawMessage `json:"tools"`
	}
	json.Unmarshal(raw, &holder)
	return holder.Tools
}

type failureReply struct {
	*APIError
	header http.Header
	limit  time.Time
}

func (r failureReply) retryable() bool { return r.Status == 500 || r.Status == 529 }

type failureContext struct {
	estimate int
	model    string
	now      time.Time
}

func classify(err error, c failureContext) failureReply {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return failureReply{APIError: apiErr}
	}
	var failure *backendFailure
	switch {
	case errors.As(err, &failure):
		return failure.reply(c)
	case errors.Is(err, errIdle):
		return failureReply{APIError: errIdleStream}
	}
	return failureReply{APIError: errCutStream}
}

func (f *backendFailure) reply(c failureContext) failureReply {
	plain := func(err *APIError) failureReply { return failureReply{APIError: err} }
	invalid := func(message string) failureReply {
		return plain(&APIError{400, "invalid_request_error", message})
	}
	switch {
	case f.source == fromHTTP && f.status == http.StatusTooManyRequests && f.has("usage_limit_reached") != "":
		return usageLimited(f.resetTime(c.now))
	case f.has("usage_not_included") != "" && f.at(http.StatusTooManyRequests):
		return plain(errNoCodexAccess)
	case f.has(quotaCodes...) != "" && f.at(http.StatusTooManyRequests, http.StatusBadRequest):
		return invalid("ChatGPT quota exhausted (" + f.has(quotaCodes...) + ").")
	case f.has(policyCodes...) != "":
		return plain(declined(f.has(policyCodes...)))
	case f.has("context_length_exceeded") != "" && f.at(http.StatusBadRequest, http.StatusRequestEntityTooLarge),
		f.source == fromHTTP && f.status == http.StatusRequestEntityTooLarge:
		return plain(overflow(c.estimate))
	case f.has(overloadCodes...) != "" && f.at(http.StatusServiceUnavailable, http.StatusTooManyRequests):
		return plain(&APIError{529, "overloaded_error", "Astra backend is overloaded (" + f.has(overloadCodes...) + ")."})
	case f.has(slowDownCodes...) != "" && f.source != fromEvent && f.at(http.StatusServiceUnavailable):
		return rateLimited(f.has(slowDownCodes...), f.slowDownDelay(c.now))
	case f.source == fromHTTP && f.status == http.StatusTooManyRequests:
		wait := retryAfterDelay(f.retryAfter, c.now)
		if wait == 0 {
			wait = rateLimitWait
		}
		return rateLimited(f.shown(f.statusOr("unknown")), wait)
	case f.has(audioCodes...) != "" && f.at(http.StatusBadRequest):
		return invalid("Astra could not read the attached audio (" + f.has(audioCodes...) + ").")
	case f.has("model_not_found") != "" && f.at(http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound),
		f.source == fromHTTP && f.status == http.StatusNotFound:
		return plain(modelUnavailable(c.model))
	case f.source == fromHTTP && f.status == http.StatusUnauthorized:
		return plain(errLoginExpired)
	case f.has(deniedCodes...) != "" && f.at(http.StatusForbidden), f.source == fromHTTP && f.status == http.StatusForbidden:
		code := f.has(deniedCodes...)
		if code == "" {
			code = f.shown(f.statusOr("unknown"))
		}
		return invalid("ChatGPT backend denied the request (" + code + ").")
	case f.has("validation_error") != "" && f.source != fromHTTP,
		f.source == fromHTTP && (f.status == http.StatusBadRequest || f.status == http.StatusUnprocessableEntity):
		message := f.label() + f.shown("unknown")
		if f.tool != "" {
			message += " (tool " + f.tool + ")"
		}
		return invalid(message)
	}
	fallback := f.statusOr("unknown")
	return plain(&APIError{500, "api_error", "Astra backend request failed (" + f.shown(fallback) + ")."})
}

func (f *backendFailure) label() string {
	switch f.source {
	case fromFailed:
		return "response.failed: "
	case fromEvent:
		return "error event: "
	}
	return fmt.Sprintf("http %d: ", f.status)
}

func (f *backendFailure) resetTime(now time.Time) time.Time {
	if f.resetsAt != nil {
		at := time.Unix(*f.resetsAt, 0)
		if at.After(now) {
			return at
		}
		return now.Add(staleResetWait).Truncate(time.Second)
	}
	wait := retryAfterDelay(f.retryAfter, now)
	if wait == 0 {
		wait = usageLimitWait
	}
	return now.Add(wait).Truncate(time.Second)
}

func (f *backendFailure) slowDownDelay(now time.Time) time.Duration {
	if wait := retryAfterDelay(f.errorRetry, now); wait > 0 {
		return wait
	}
	if f.hint > 0 {
		return f.hint
	}
	return slowDownWait
}

func rateLimited(code string, wait time.Duration) failureReply {
	reply := failureReply{
		APIError: &APIError{529, "overloaded_error", "Astra backend is rate limited (" + code + ")."},
		header:   http.Header{},
	}
	reply.header.Set("retry-after", strconv.FormatInt(int64(math.Ceil(wait.Seconds())), 10))
	return reply
}
