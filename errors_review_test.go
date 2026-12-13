package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestHTTP503WithContextLengthCodeFollowsThe503Row(t *testing.T) {
	env := newTestEnv(t, status(503, errorEnvelope("context_length_exceeded")))
	wantFailure(t, env.post(t, "/v1/messages", plainRequest), 500, "api_error", "Astra backend request failed (context_length_exceeded).")
}

func TestHTTP413WithoutCodeIsOverflow(t *testing.T) {
	env := newTestEnv(t, status(413, `{}`))
	wantFailure(t, env.post(t, "/v1/messages", plainRequest), 400, "invalid_request_error", "prompt is too long: 869820 tokens > 828400 maximum")
}

func modelsAnswerAfterCaching(t *testing.T, answer func(http.ResponseWriter)) (*testGatewayEnv, *httpResult) {
	env := newTestEnv(t, okText, okText)
	env.postLoop(t, engineStream)
	env.gateway.backend.staleModels(Identity{env.login.AccountID, env.login.UserID, env.login.LoginOwner})
	env.codex.mu.Lock()
	env.codex.models = answer
	env.codex.mu.Unlock()
	return env, env.postLoop(t, engineStream)
}

func TestModelsUsageLimitWithCachedListFailsTheRequest(t *testing.T) {
	_, got := modelsAnswerAfterCaching(t, func(w http.ResponseWriter) { usageLimit(3*time.Hour)(w, nil) })
	if got.code != 400 || !strings.Contains(got.body, untilAfter(3*time.Hour)) {
		t.Fatal(got.code, got.body)
	}
}

func TestModelsUsageLimitWithCachedListSetsTheQuota(t *testing.T) {
	env, _ := modelsAnswerAfterCaching(t, func(w http.ResponseWriter) { usageLimit(3*time.Hour)(w, nil) })
	env.postLoop(t, engineStream)
	if n := len(env.codex.posts()); n != 1 {
		t.Fatalf("%d backend requests", n)
	}
}

func TestModelsPlanDenialWithCachedListFailsTheRequest(t *testing.T) {
	_, got := modelsAnswerAfterCaching(t, func(w http.ResponseWriter) {
		w.WriteHeader(403)
		w.Write([]byte(errorEnvelope("codex_workspace_access_denied")))
	})
	if got.code != 400 {
		t.Fatal(got.code, got.body)
	}
}

func TestModelsServerErrorWithCachedListUsesTheCache(t *testing.T) {
	_, got := modelsAnswerAfterCaching(t, func(w http.ResponseWriter) { w.WriteHeader(503) })
	if got.code != 200 {
		t.Fatal(got.code, got.body)
	}
}

func errorFor(t *testing.T, model string) string {
	env := newTestEnv(t)
	return env.post(t, "/v1/messages", string(encodeJSON(Object{"model": model, "messages": []any{}}))).Body.String()
}

func TestErrorMessageRedactsStoredTokens(t *testing.T) {
	env := newTestEnv(t)
	body := env.post(t, "/v1/messages", string(encodeJSON(Object{"model": env.login.Refresh, "messages": []any{}}))).Body.String()
	if strings.Contains(body, env.login.Refresh) {
		t.Fatal(body)
	}
}

func TestErrorMessageRedactsJWTShapedText(t *testing.T) {
	jwt := testJWT(t, map[string]any{"k": "v"})
	if body := errorFor(t, jwt); strings.Contains(body, jwt) {
		t.Fatal(body)
	}
}

func TestErrorMessageRedactsTokensSplitByUnprintableCharacters(t *testing.T) {
	env := newTestEnv(t)
	split := env.login.Refresh[:10] + "é" + env.login.Refresh[10:]
	body := env.post(t, "/v1/messages", string(encodeJSON(Object{"model": split, "messages": []any{}}))).Body.String()
	if strings.Contains(body, env.login.Refresh) {
		t.Fatal(body)
	}
}

func TestErrorMessageIsAtMost200Characters(t *testing.T) {
	var body errorBody
	decodeBody(t, errorFor(t, strings.Repeat("a", 500)), &body)
	if n := len(body.Error.Message); n > 200 {
		t.Fatalf("message of %d characters", n)
	}
}

func TestErrorMessageKeepsOnlyPrintableASCII(t *testing.T) {
	var body errorBody
	decodeBody(t, errorFor(t, "gpté\u001b[31m x"), &body)
	if strings.ContainsFunc(body.Error.Message, func(r rune) bool { return r < 0x20 || r > 0x7e }) {
		t.Fatalf("%q", body.Error.Message)
	}
}

func TestToolNameInErrorIsRedacted(t *testing.T) {
	env := newTestEnv(t)
	jwt := testJWT(t, map[string]any{"k": "v"})
	body := env.post(t, "/v1/messages", string(encodeJSON(Object{"model": "gpt-6.3-astra", "messages": []any{}, "tools": []any{Object{"name": jwt, "input_schema": Object{}}}}))).Body.String()
	if strings.Contains(body, jwt) {
		t.Fatal(body)
	}
}

func decodeBody(t *testing.T, body string, target any) {
	t.Helper()
	if err := json.Unmarshal([]byte(body), target); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
}

func TestSlugMissingFromTheCachedListReadsTheListAgain(t *testing.T) {
	env := newTestEnv(t, okText, okText)
	env.post(t, "/v1/messages", plainRequest)
	env.codex.mu.Lock()
	env.codex.models = func(w http.ResponseWriter) {
		w.Write([]byte(`{"models":[{"slug":"gpt-6.3-astra"},{"slug":"gpt-new"}]}`))
	}
	env.codex.mu.Unlock()
	if w := env.post(t, "/v1/messages", `{"model":"gpt-new","messages":[{"role":"user","content":"hi"}]}`); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
}
