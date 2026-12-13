package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type backendGate struct {
	t          *testing.T
	arrived    chan struct{}
	release    chan struct{}
	cancelled  chan struct{}
	registered sync.Once
	opened     sync.Once
}

func newBackendGate(t *testing.T) *backendGate {
	return &backendGate{t: t, arrived: make(chan struct{}, 8), release: make(chan struct{}), cancelled: make(chan struct{}, 8)}
}

func (g *backendGate) open() { g.opened.Do(func() { close(g.release) }) }

func (g *backendGate) then(next func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		g.registered.Do(func() { g.t.Cleanup(g.open) })
		g.arrived <- struct{}{}
		select {
		case <-g.release:
			next(w, r)
		case <-r.Context().Done():
			g.cancelled <- struct{}{}
		}
	}
}

func (g *backendGate) wait(t *testing.T, c chan struct{}, what string) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for " + what)
	}
}

const detachedBody = `{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"hi"}],"stream":false}` + "  \t "

type pending struct {
	w      *httptest.ResponseRecorder
	cancel context.CancelFunc
	done   chan struct{}
}

func (e *testGatewayEnv) start(body string, headers ...string) *pending {
	ctx, cancel := context.WithCancel(context.Background())
	r := httptest.NewRequest(http.MethodPost, "http://astra.local/v1/messages", strings.NewReader(body)).WithContext(ctx)
	r.Header.Set("x-astra-cache-key", "sess")
	r.Header.Set("x-astra-loop-key", loopKey)
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	p := &pending{w: httptest.NewRecorder(), cancel: cancel, done: make(chan struct{})}
	go func() {
		e.gateway.ServeHTTP(p.w, r)
		close(p.done)
	}()
	return p
}

func (p *pending) finish(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	select {
	case <-p.done:
	case <-time.After(3 * time.Second):
		t.Fatal("request did not finish")
	}
	return p.w
}

func (e *testGatewayEnv) detach(body string) *pending {
	return e.start(body, "x-astra-detach", "1")
}

func (e *testGatewayEnv) flightsSettled(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		e.gateway.mu.Lock()
		n := len(e.gateway.flights)
		e.gateway.mu.Unlock()
		if n == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d flights still registered", n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func abandonedDetached(t *testing.T, gate *backendGate, env *testGatewayEnv) {
	t.Helper()
	first := env.detach(detachedBody)
	gate.wait(t, gate.arrived, "backend request")
	first.cancel()
	first.finish(t)
}

func TestDetachedCallSurvivesClientDisconnect(t *testing.T) {
	gate := newBackendGate(t)
	env := newTestEnv(t, gate.then(okText))
	abandonedDetached(t, gate, env)
	gate.open()
	second := env.detach(detachedBody).finish(t)
	if second.Code != 200 || !strings.Contains(second.Body.String(), `"text":"ok"`) {
		t.Fatal(second.Code, second.Body.String())
	}
}

func TestDetachedResultNoClientReceivedCostsOneBackendCall(t *testing.T) {
	gate := newBackendGate(t)
	env := newTestEnv(t, gate.then(okText))
	abandonedDetached(t, gate, env)
	gate.open()
	env.detach(detachedBody).finish(t)
	if n := len(env.codex.posts()); n != 1 {
		t.Fatalf("%d backend requests", n)
	}
}

func TestDetachedResendAttachesToTheRunningCall(t *testing.T) {
	gate := newBackendGate(t)
	env := newTestEnv(t, gate.then(okText))
	first := env.detach(detachedBody)
	gate.wait(t, gate.arrived, "backend request")
	second := env.detach(detachedBody)
	time.Sleep(100 * time.Millisecond)
	gate.open()
	a, b := first.finish(t), second.finish(t)
	if a.Code != 200 || b.Code != 200 || a.Body.String() != b.Body.String() || len(env.codex.posts()) != 1 {
		t.Fatal(a.Code, b.Code, len(env.codex.posts()))
	}
}

func TestDetachedResultIsDeliveredOnce(t *testing.T) {
	env := newTestEnv(t, okText, okText)
	env.detach(detachedBody).finish(t)
	env.detach(detachedBody).finish(t)
	if n := len(env.codex.posts()); n != 2 {
		t.Fatalf("%d backend requests", n)
	}
}

func TestDetachedKeptResultExpiresAfterTenMinutes(t *testing.T) {
	gate := newBackendGate(t)
	env := newTestEnv(t, gate.then(okText), okText)
	abandonedDetached(t, gate, env)
	gate.open()
	env.clock.fire(t, 10*time.Minute)
	env.flightsSettled(t)
	env.detach(detachedBody).finish(t)
	if n := len(env.codex.posts()); n != 2 {
		t.Fatalf("%d backend requests", n)
	}
}

func TestDetachedFailureIsNotKept(t *testing.T) {
	gate := newBackendGate(t)
	env := newTestEnv(t, gate.then(status(503, errorEnvelope("server_is_overloaded"))), okText)
	abandonedDetached(t, gate, env)
	gate.open()
	env.flightsSettled(t)
	if w := env.detach(detachedBody).finish(t); w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
}

func TestDetachedFailureReachesAttachedClient(t *testing.T) {
	env := newTestEnv(t, status(503, errorEnvelope("server_is_overloaded")))
	wantFailure(t, env.detach(detachedBody).finish(t), 529, "overloaded_error", "Astra backend is overloaded (server_is_overloaded).")
}

func TestDetachedKeptResultIsNotGivenToAnotherIdentity(t *testing.T) {
	gate := newBackendGate(t)
	env := newTestEnv(t, gate.then(okText), okText)
	abandonedDetached(t, gate, env)
	gate.open()
	env.clock.armed(t, 10*time.Minute)
	writeAuthFile(t, env.auth.path, newTestLogin(t).document())
	env.detach(detachedBody).finish(t)
	if n := len(env.codex.posts()); n != 2 {
		t.Fatalf("%d backend requests", n)
	}
}

func TestDetachedCallsOfAnotherLoopKeyRunSeparately(t *testing.T) {
	env := newTestEnv(t, okText, okText)
	env.detach(detachedBody).finish(t)
	env.start(detachedBody, "x-astra-detach", "1", "x-astra-loop-key", "sess/other").finish(t)
	if n := len(env.codex.posts()); n != 2 {
		t.Fatalf("%d backend requests", n)
	}
}

func TestUndetachedNonStreamRequestCancelsOnDisconnect(t *testing.T) {
	gate := newBackendGate(t)
	env := newTestEnv(t, gate.then(okText))
	p := env.start(detachedBody)
	gate.wait(t, gate.arrived, "backend request")
	p.cancel()
	gate.wait(t, gate.cancelled, "backend cancellation")
}

func TestDetachHeaderWithoutStreamFalseCancelsOnDisconnect(t *testing.T) {
	gate := newBackendGate(t)
	env := newTestEnv(t, gate.then(okText))
	p := env.detach(plainNoStream)
	gate.wait(t, gate.arrived, "backend request")
	p.cancel()
	gate.wait(t, gate.cancelled, "backend cancellation")
}

func TestDetachedCallStopsAtThirtyMinutes(t *testing.T) {
	gate := newBackendGate(t)
	env := newTestEnv(t, gate.then(okText))
	p := env.detach(detachedBody)
	gate.wait(t, gate.arrived, "backend request")
	env.clock.fire(t, 30*time.Minute)
	gate.wait(t, gate.cancelled, "backend cancellation")
	wantFailure(t, p.finish(t), 500, "api_error", "Astra request took longer than 30 minutes.")
}

func TestGatewayShutdownCancelsDetachedCall(t *testing.T) {
	gate := newBackendGate(t)
	env := newTestEnv(t, gate.then(okText))
	ctx, cancel := context.WithCancel(context.Background())
	env.gateway.ctx = ctx
	env.detach(detachedBody)
	gate.wait(t, gate.arrived, "backend request")
	cancel()
	gate.wait(t, gate.cancelled, "backend cancellation")
}
