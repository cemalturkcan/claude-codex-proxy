package main

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func usageLimit(d time.Duration) func(http.ResponseWriter, *http.Request) {
	return status(429, `{"error":{"type":"usage_limit_reached","resets_at":`+unixAfter(d)+`}}`)
}

func limitedEnv(t *testing.T, responses ...func(http.ResponseWriter, *http.Request)) *testGatewayEnv {
	t.Helper()
	env := newTestEnv(t, append([]func(http.ResponseWriter, *http.Request){usageLimit(3 * time.Hour)}, responses...)...)
	env.post(t, "/v1/messages", plainRequest)
	return env
}

func TestLimitedRequestIsAnsweredWithoutBackend(t *testing.T) {
	env := limitedEnv(t)
	env.post(t, "/v1/messages", plainRequest)
	if n := len(env.codex.posts()); n != 1 {
		t.Fatalf("%d backend requests", n)
	}
}

func TestLimitedRequestReadsNoModelList(t *testing.T) {
	env := limitedEnv(t)
	env.gateway.backend.staleModels(Identity{env.login.AccountID, env.login.UserID, env.login.LoginOwner})
	env.post(t, "/v1/messages", plainRequest)
	if n := len(env.codex.modelReads()); n != 1 {
		t.Fatalf("%d model reads", n)
	}
}

func TestLimitedRequestGetsUsageLimitError(t *testing.T) {
	env := limitedEnv(t)
	wantFailure(t, env.post(t, "/v1/messages", plainRequest), 400, "invalid_request_error", untilAfter(3*time.Hour))
}

func TestLimitedRequestCarriesLimitResetHeader(t *testing.T) {
	env := limitedEnv(t)
	w := env.post(t, "/v1/messages", plainRequest)
	if got := w.Header().Get("x-astra-limit-reset"); got != unixAfter(3*time.Hour) {
		t.Fatal(got)
	}
}

func TestLimitedRequestCarriesAccountHeader(t *testing.T) {
	env := limitedEnv(t)
	w := env.post(t, "/v1/messages", plainRequest)
	if got := w.Header().Get("x-astra-account"); got != env.account() {
		t.Fatal(got)
	}
}

func TestLimitHoldsUntilJustBeforeReset(t *testing.T) {
	env := limitedEnv(t)
	env.clock.advance(3*time.Hour - time.Second)
	wantFailure(t, env.post(t, "/v1/messages", plainRequest), 400, "invalid_request_error", untilAfter(3*time.Hour))
}

func TestLimitClearsAtReset(t *testing.T) {
	env := limitedEnv(t, okText)
	env.clock.advance(3 * time.Hour)
	if w := env.post(t, "/v1/messages", plainRequest); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestLimitKeepsTheLatestValueSeen(t *testing.T) {
	arrived := make(chan struct{})
	release := make(chan struct{})
	env := newTestEnv(t,
		func(w http.ResponseWriter, r *http.Request) {
			close(arrived)
			<-release
			usageLimit(time.Hour)(w, r)
		},
		usageLimit(3*time.Hour))
	done := make(chan struct{})
	go func() {
		env.post(t, "/v1/messages", plainRequest)
		close(done)
	}()
	<-arrived
	env.post(t, "/v1/messages", plainRequest)
	close(release)
	<-done
	wantFailure(t, env.post(t, "/v1/messages", plainRequest), 400, "invalid_request_error", untilAfter(time.Hour))
}

func TestCountTokensIsNeverLimited(t *testing.T) {
	env := limitedEnv(t)
	if w := env.post(t, "/v1/messages/count_tokens", plainRequest); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestThreadContinueWhileLimitedIsThreadNotFound(t *testing.T) {
	env := limitedEnv(t)
	w := env.post(t, "/v1/messages", `{"model":"gpt-6.3-astra","stream":true,"thread":{"type":"continue","previous_message_id":"msg_1"},"messages":[{"role":"user","content":"two"}]}`)
	if w.Code != 404 || !strings.Contains(w.Body.String(), "thread_not_found") {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestLimitBelongsToTheIdentity(t *testing.T) {
	env := limitedEnv(t, okText)
	other := newTestLogin(t)
	writeAuthFile(t, env.auth.path, other.document())
	if w := env.post(t, "/v1/messages", plainRequest); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestOtherFailuresDoNotLimit(t *testing.T) {
	env := newTestEnv(t, status(429, `{"error":{"type":"usage_not_included"}}`), okText)
	env.post(t, "/v1/messages", plainRequest)
	if w := env.post(t, "/v1/messages", plainRequest); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
}
