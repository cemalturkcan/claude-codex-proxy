package main

import (
	"encoding/base64"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

type errorRow struct {
	name    string
	backend func(http.ResponseWriter, *http.Request)
	status  int
	kind    string
	message string
	header  map[string]string
}

func statusWith(code int, headers map[string]string, body string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		for name, value := range headers {
			w.Header().Set(name, value)
		}
		status(code, body)(w, r)
	}
}

func failedWith(errorJSON string) func(http.ResponseWriter, *http.Request) {
	return sse(`{"type":"response.created","response":{"id":"resp_1"}}`, `{"type":"response.failed","response":{"id":"resp_1","status":"failed","error":`+errorJSON+`}}`)
}

func bareWith(errorJSON string) func(http.ResponseWriter, *http.Request) {
	return sse(`{"type":"error","error":`+errorJSON+`}`, itemDone(0, backendMessage("msg_1", "ok")), completedEvent(""))
}

func codeJSON(code string) string { return `{"code":"` + code + `","message":"private backend text"}` }

func errorEnvelope(code string) string { return `{"error":` + codeJSON(code) + `}` }

func unixAfter(d time.Duration) string { return strconv.FormatInt(testNow.Add(d).Unix(), 10) }

func untilAfter(d time.Duration) string {
	return "Astra usage limit reached until " + testNow.Add(d).Format(time.RFC3339) + "."
}

func runErrorRows(t *testing.T, rows []errorRow) {
	t.Helper()
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			env := newTestEnv(t, row.backend)
			w := env.post(t, "/v1/messages", plainRequest)
			wantFailure(t, w, row.status, row.kind, row.message)
			for name, value := range row.header {
				if got := w.Header().Get(name); got != value {
					t.Fatalf("header %s = %q, want %q", name, got, value)
				}
			}
			if strings.Contains(w.Body.String(), "private backend text") {
				t.Fatal("backend message forwarded")
			}
			if n := len(env.codex.posts()); n != 1 {
				t.Fatalf("%d backend requests", n)
			}
		})
	}
}

func TestErrorRowUsageLimitReached(t *testing.T) {
	limit := func(d time.Duration) map[string]string {
		return map[string]string{"x-astra-limit-reset": unixAfter(d)}
	}
	runErrorRows(t, []errorRow{
		{"resets_at in the future", status(429, `{"error":{"type":"usage_limit_reached","resets_at":`+unixAfter(3*time.Hour)+`}}`), 400, "invalid_request_error", untilAfter(3 * time.Hour), limit(3 * time.Hour)},
		{"resets_at in the past", status(429, `{"error":{"type":"usage_limit_reached","resets_at":`+unixAfter(-time.Hour)+`}}`), 400, "invalid_request_error", untilAfter(30 * time.Second), limit(30 * time.Second)},
		{"Retry-After without resets_at", statusWith(429, map[string]string{"Retry-After": "90"}, `{"error":{"type":"usage_limit_reached"}}`), 400, "invalid_request_error", untilAfter(90 * time.Second), limit(90 * time.Second)},
		{"no reset given", status(429, `{"error":{"type":"usage_limit_reached"}}`), 400, "invalid_request_error", untilAfter(time.Minute), limit(time.Minute)},
	})
}

func TestErrorRowUsageNotIncluded(t *testing.T) {
	const message = "This ChatGPT plan has no Codex access."
	runErrorRows(t, []errorRow{
		{"http 429", status(429, `{"error":{"type":"usage_not_included"}}`), 400, "invalid_request_error", message, nil},
		{"response.failed", failedWith(codeJSON("usage_not_included")), 400, "invalid_request_error", message, nil},
		{"bare error", bareWith(codeJSON("usage_not_included")), 400, "invalid_request_error", message, nil},
	})
}

func TestErrorRowQuotaExhausted(t *testing.T) {
	var rows []errorRow
	for _, code := range []string{"insufficient_quota", "credit_balance_exhausted", "organization_usage_limit_exceeded", "api_key_spend_limit_exceeded", "project_spend_limit_exceeded", "organization_spend_limit_exceeded", "budget_reached"} {
		message := "ChatGPT quota exhausted (" + code + ")."
		rows = append(rows,
			errorRow{"http 429 " + code, status(429, errorEnvelope(code)), 400, "invalid_request_error", message, nil},
			errorRow{"http 400 " + code, status(400, errorEnvelope(code)), 400, "invalid_request_error", message, nil},
			errorRow{"response.failed " + code, failedWith(codeJSON(code)), 400, "invalid_request_error", message, nil},
			errorRow{"bare error " + code, bareWith(codeJSON(code)), 400, "invalid_request_error", message, nil})
	}
	rows = append(rows, errorRow{"error.type on 429", status(429, `{"error":{"type":"insufficient_quota"}}`), 400, "invalid_request_error", "ChatGPT quota exhausted (insufficient_quota).", nil})
	runErrorRows(t, rows)
}

func TestErrorRowOther429(t *testing.T) {
	runErrorRows(t, []errorRow{
		{"no Retry-After", status(429, errorEnvelope("route_rate_limit_exceeded")), 529, "overloaded_error", "Astra backend is rate limited (http 429).", map[string]string{"retry-after": "60"}},
		{"Retry-After", statusWith(429, map[string]string{"Retry-After": "120"}, `{}`), 529, "overloaded_error", "Astra backend is rate limited (http 429).", map[string]string{"retry-after": "120"}},
	})
}

func TestErrorRowSlowDown(t *testing.T) {
	rows := []errorRow{
		{"http 503 error.headers string", status(503, `{"error":{"code":"slow_down","headers":{"retry-after":"7"}}}`), 529, "overloaded_error", "Astra backend is rate limited (slow_down).", map[string]string{"retry-after": "7"}},
		{"http 503 error.headers array", status(503, `{"error":{"code":"slow_down","headers":{"Retry-After":["9"]}}}`), 529, "overloaded_error", "Astra backend is rate limited (slow_down).", map[string]string{"retry-after": "9"}},
		{"http 503 hint in seconds", status(503, `{"error":{"code":"slow_down","message":"Try again in 2.5s"}}`), 529, "overloaded_error", "Astra backend is rate limited (slow_down).", map[string]string{"retry-after": "3"}},
		{"http 503 hint in ms", status(503, `{"error":{"code":"slow_down","message":"please try again in 1500ms"}}`), 529, "overloaded_error", "Astra backend is rate limited (slow_down).", map[string]string{"retry-after": "2"}},
		{"http 503 hint in words", status(503, `{"error":{"code":"rate_limit_exceeded","message":"Try again in 3 seconds."}}`), 529, "overloaded_error", "Astra backend is rate limited (rate_limit_exceeded).", map[string]string{"retry-after": "3"}},
		{"http 503 overflowing hint", status(503, `{"error":{"code":"slow_down","message":"Try again in 99999999999999999999 seconds"}}`), 529, "overloaded_error", "Astra backend is rate limited (slow_down).", map[string]string{"retry-after": "86400"}},
		{"http 503 no hint", status(503, errorEnvelope("slow_down")), 529, "overloaded_error", "Astra backend is rate limited (slow_down).", map[string]string{"retry-after": "30"}},
		{"response.failed hint", failedWith(`{"code":"rate_limit_exceeded","message":"Try again in 4 seconds."}`), 529, "overloaded_error", "Astra backend is rate limited (rate_limit_exceeded).", map[string]string{"retry-after": "4"}},
		{"response.failed error.headers", failedWith(`{"code":"slow_down","headers":{"retry-after":["11"]}}`), 529, "overloaded_error", "Astra backend is rate limited (slow_down).", map[string]string{"retry-after": "11"}},
	}
	runErrorRows(t, rows)
}

func TestErrorRowSlowDownBareErrorIsIgnored(t *testing.T) {
	_, body := streamOf(t, `{"type":"error","error":{"code":"slow_down"}}`, itemDone(0, backendMessage("msg_1", "ok")), completedEvent(""))
	if !strings.Contains(body, "message_stop") {
		t.Fatal(body)
	}
}

func TestErrorRowOverloaded(t *testing.T) {
	var rows []errorRow
	for _, code := range []string{"server_is_overloaded", "policy_capacity_unavailable", "flex_unavailable"} {
		message := "Astra backend is overloaded (" + code + ")."
		rows = append(rows,
			errorRow{"http 503 " + code, status(503, errorEnvelope(code)), 529, "overloaded_error", message, nil},
			errorRow{"http 429 " + code, status(429, errorEnvelope(code)), 529, "overloaded_error", message, nil},
			errorRow{"response.failed " + code, failedWith(codeJSON(code)), 529, "overloaded_error", message, nil},
			errorRow{"bare error " + code, bareWith(codeJSON(code)), 529, "overloaded_error", message, nil})
	}
	runErrorRows(t, rows)
}

func TestErrorRowContextLength(t *testing.T) {
	const message = "prompt is too long: 869820 tokens > 828400 maximum"
	runErrorRows(t, []errorRow{
		{"http 400", status(400, errorEnvelope("context_length_exceeded")), 400, "invalid_request_error", message, nil},
		{"http 413", status(413, ``), 400, "invalid_request_error", message, nil},
		{"response.failed", failedWith(codeJSON("context_length_exceeded")), 400, "invalid_request_error", message, nil},
		{"bare error", bareWith(codeJSON("context_length_exceeded")), 400, "invalid_request_error", message, nil},
	})
}

func TestErrorRowPolicy(t *testing.T) {
	var rows []errorRow
	for _, code := range []string{"invalid_prompt", "cyber_policy", "bio_policy", "content_policy_violation", "misalignment_policy_violation"} {
		message := "Astra declined this request (" + code + ")."
		rows = append(rows,
			errorRow{"http 400 " + code, status(400, errorEnvelope(code)), 400, "invalid_request_error", message, nil},
			errorRow{"http 403 " + code, status(403, errorEnvelope(code)), 400, "invalid_request_error", message, nil},
			errorRow{"response.failed " + code, failedWith(codeJSON(code)), 400, "invalid_request_error", message, nil},
			errorRow{"bare error " + code, bareWith(codeJSON(code)), 400, "invalid_request_error", message, nil})
	}
	runErrorRows(t, rows)
}

func TestErrorRowAudio(t *testing.T) {
	var rows []errorRow
	for _, code := range []string{"audio_too_large", "audio_too_short", "invalid_audio", "invalid_audio_data", "invalid_audio_format", "missing_audio_sample_rate"} {
		message := "Astra could not read the attached audio (" + code + ")."
		rows = append(rows,
			errorRow{"http 400 " + code, status(400, errorEnvelope(code)), 400, "invalid_request_error", message, nil},
			errorRow{"response.failed " + code, failedWith(codeJSON(code)), 400, "invalid_request_error", message, nil},
			errorRow{"bare error " + code, bareWith(codeJSON(code)), 400, "invalid_request_error", message, nil})
	}
	runErrorRows(t, rows)
}

func TestErrorRowModelNotFound(t *testing.T) {
	const message = "Model gpt-6.3-astra is not available for this ChatGPT account."
	runErrorRows(t, []errorRow{
		{"http 400", status(400, errorEnvelope("model_not_found")), 404, "not_found_error", message, nil},
		{"http 403", status(403, errorEnvelope("model_not_found")), 404, "not_found_error", message, nil},
		{"http 404", status(404, errorEnvelope("model_not_found")), 404, "not_found_error", message, nil},
		{"plain 404", status(404, `{"detail":"Not Found"}`), 404, "not_found_error", message, nil},
		{"response.failed", failedWith(codeJSON("model_not_found")), 404, "not_found_error", message, nil},
		{"bare error", bareWith(codeJSON("model_not_found")), 404, "not_found_error", message, nil},
	})
}

func errorJSONHeader(code string) map[string]string {
	return map[string]string{"X-Error-Json": base64.StdEncoding.EncodeToString([]byte(`{"error":{"code":"` + code + `"}}`))}
}

func TestErrorRowDenied(t *testing.T) {
	var rows []errorRow
	for _, code := range []string{"invalid_workspace_selected", "codex_workspace_access_denied", "access_program_not_enabled", "invalid_access_program", "unsupported_access_program", "inference_hook_denied", "request_authorization_denied"} {
		message := "ChatGPT backend denied the request (" + code + ")."
		rows = append(rows,
			errorRow{"http 403 error.code " + code, status(403, errorEnvelope(code)), 400, "invalid_request_error", message, nil},
			errorRow{"response.failed " + code, failedWith(codeJSON(code)), 400, "invalid_request_error", message, nil},
			errorRow{"bare error " + code, bareWith(codeJSON(code)), 400, "invalid_request_error", message, nil})
	}
	rows = append(rows,
		errorRow{"http 403 detail.code", status(403, `{"detail":{"code":"codex_workspace_access_denied"}}`), 400, "invalid_request_error", "ChatGPT backend denied the request (codex_workspace_access_denied).", nil},
		errorRow{"http 403 X-Error-Json", statusWith(403, errorJSONHeader("request_authorization_denied"), `denied`), 400, "invalid_request_error", "ChatGPT backend denied the request (request_authorization_denied).", nil},
		errorRow{"http 403 undecodable X-Error-Json", statusWith(403, map[string]string{"X-Error-Json": "not base64!"}, `denied`), 400, "invalid_request_error", "ChatGPT backend denied the request (http 403).", nil},
		errorRow{"other 403", status(403, `<html>forbidden</html>`), 400, "invalid_request_error", "ChatGPT backend denied the request (http 403).", nil})
	runErrorRows(t, rows)
}

func TestErrorRowValidation(t *testing.T) {
	runErrorRows(t, []errorRow{
		{"http 400 validation_error", status(400, `{"error":{"type":"invalid_request_error","code":"validation_error","message":"private backend text"}}`), 400, "invalid_request_error", "http 400: validation_error", nil},
		{"other 400", status(400, errorEnvelope("brand_new_code")), 400, "invalid_request_error", "http 400: unknown", nil},
		{"422", status(422, errorEnvelope("validation_error")), 400, "invalid_request_error", "http 422: validation_error", nil},
		{"response.failed", failedWith(codeJSON("validation_error")), 400, "invalid_request_error", "response.failed: validation_error", nil},
		{"bare error remembered until EOF", sse(`{"type":"error","error":` + codeJSON("validation_error") + `}`), 400, "invalid_request_error", "error event: validation_error", nil},
	})
}

const twoToolRequest = `{"model":"gpt-6.3-astra","stream":true,"tools":[{"name":"Read","input_schema":{"type":"object"}},{"name":"Broken_Tool","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`

func TestErrorRowValidationNamesTheToolOfTheParam(t *testing.T) {
	env := newTestEnv(t, status(400, `{"error":{"type":"invalid_request_error","code":"validation_error","param":"input[0].tools[0].tools[1].parameters","message":"private backend text"}}`))
	wantFailure(t, env.post(t, "/v1/messages", twoToolRequest), 400, "invalid_request_error", "http 400: validation_error (tool Broken_Tool)")
}

func TestErrorRowValidationNamesTheToolOfAClassicParam(t *testing.T) {
	env := newTestEnv(t, failedWith(`{"code":"validation_error","param":"tools[1].parameters"}`))
	wantFailure(t, env.post(t, "/v1/messages", strings.Replace(twoToolRequest, "gpt-6.3-astra", "gpt-classic", 1)), 400, "invalid_request_error", "response.failed: validation_error (tool Broken_Tool)")
}

func TestErrorRowValidationParamOutsideToolsNamesNoTool(t *testing.T) {
	env := newTestEnv(t, status(400, `{"error":{"code":"validation_error","param":"input[2].content"}}`))
	wantFailure(t, env.post(t, "/v1/messages", twoToolRequest), 400, "invalid_request_error", "http 400: validation_error")
}

func TestErrorRowTransient(t *testing.T) {
	runErrorRows(t, []errorRow{
		{"503 without a listed code", status(503, errorEnvelope("whatever")), 500, "api_error", "Astra backend request failed (http 503).", nil},
		{"408", status(408, ``), 500, "api_error", "Astra backend request failed (http 408).", nil},
		{"502", status(502, `<html>`), 500, "api_error", "Astra backend request failed (http 502).", nil},
		{"500 server_error", status(500, errorEnvelope("server_error")), 500, "api_error", "Astra backend request failed (server_error).", nil},
		{"3xx", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://example.invalid/", http.StatusFound)
		}, 500, "api_error", "Astra backend request failed (http 302).", nil},
		{"response.failed unlisted code", failedWith(codeJSON("server_error")), 500, "api_error", "Astra backend request failed (server_error).", nil},
		{"response.failed unknown code", failedWith(codeJSON("brand_new_code")), 500, "api_error", "Astra backend request failed (unknown).", nil},
		{"bare unlisted code remembered until EOF", sse(`{"type":"error","error":` + codeJSON("slow_down") + `}`), 500, "api_error", "Astra backend request failed (slow_down).", nil},
		{"stream closed before completed", sse(), 500, "api_error", "stream closed before response.completed", nil},
	})
}

func TestErrorRowGatewayMadeTransient(t *testing.T) {
	runErrorRows(t, []errorRow{
		{"incomplete interrupted", sse(`{"type":"response.incomplete","response":{"incomplete_details":{"reason":"interrupted"}}}`), 500, "api_error", "Astra stopped before finishing the response (interrupted).", nil},
		{"invalid tool arguments", sse(itemDone(0, callItem("call_1", "Read", `"x"`)), completedEvent("")), 500, "api_error", "Astra returned invalid tool arguments.", nil},
	})
}

func TestErrorRowGatewayMadeDeterministic(t *testing.T) {
	runErrorRows(t, []errorRow{
		{"incomplete max_output_tokens", sse(`{"type":"response.incomplete","response":{"incomplete_details":{"reason":"max_output_tokens"}}}`), 400, "invalid_request_error", "Astra returned an unusable response (max_output_tokens).", nil},
		{"incomplete other reason", sse(`{"type":"response.incomplete","response":{"incomplete_details":{"reason":"private_reason"}}}`), 400, "invalid_request_error", "Astra returned an unusable response (incomplete).", nil},
	})
}
