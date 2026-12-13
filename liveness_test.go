package main

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func staged(release <-chan struct{}, first []string, rest ...string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		sse(first...)(w, r)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		sse(rest...)(w, r)
		<-r.Context().Done()
	}
}

func (c *streamClient) event(t *testing.T) string {
	t.Helper()
	type read struct {
		event string
		err   error
	}
	got := make(chan read, 1)
	go func() {
		var name string
		for {
			line, err := c.reader.ReadString('\n')
			if err != nil {
				got <- read{err: err}
				return
			}
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "event: ") {
				name = strings.TrimPrefix(line, "event: ")
			}
			if data, ok := strings.CutPrefix(line, "data: "); ok {
				got <- read{event: name + " " + data}
				return
			}
		}
	}()
	select {
	case r := <-got:
		if r.err != nil {
			t.Fatalf("stream ended: %v", r.err)
		}
		return r.event
	case <-time.After(3 * time.Second):
		c.resp.Body.Close()
		t.Fatal("no event within 3 s")
	}
	return ""
}

func (c *streamClient) events(t *testing.T, n int) []string {
	t.Helper()
	out := make([]string, n)
	for i := range out {
		out[i] = c.event(t)
	}
	return out
}

func wantSequence(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

type liveStream struct {
	env     *testGatewayEnv
	stream  *streamClient
	release chan struct{}
}

func openLive(t *testing.T, first []string, rest ...string) *liveStream {
	t.Helper()
	release := make(chan struct{})
	env := newTestEnv(t, staged(release, first, rest...))
	server := httptest.NewServer(env.gateway)
	t.Cleanup(server.Close)
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	return &liveStream{env: env, stream: openStream(t, server, plainRequest), release: release}
}

func openCommittedByTimer(t *testing.T, rest ...string) *liveStream {
	t.Helper()
	release := make(chan struct{})
	env := newTestEnv(t, staged(release, nil, rest...))
	server := httptest.NewServer(env.gateway)
	t.Cleanup(server.Close)
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	go env.clock.fire(t, 60*time.Second)
	return &liveStream{env: env, stream: openStream(t, server, plainRequest), release: release}
}

var (
	keepaliveSig    = "astra1." + base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"k":1}`))
	messageAdded    = itemAdded(0, `{"id":"msg_1","type":"message","role":"assistant","content":[]}`)
	reasoningAdded  = itemAdded(0, `{"id":"rs_1","type":"reasoning","summary":[]}`)
	emptyThinking   = thinkingDeltaOut(0, "")
	keepaliveOpened = thinkingStart(0)
)

func TestTimedCommitOpensKeepaliveThinkingBlock(t *testing.T) {
	live := openCommittedByTimer(t)
	wantSequence(t, live.stream.events(t, 2), messageStart("msg_TEST2"), keepaliveOpened)
}

func TestKeepaliveBlockGetsEmptyThinkingDeltaEverySixtySeconds(t *testing.T) {
	live := openCommittedByTimer(t)
	live.stream.events(t, 2)
	live.env.clock.fireGeneration(t, deltaEvery, 2)
	live.env.clock.fireGeneration(t, deltaEvery, 3)
	wantSequence(t, live.stream.events(t, 2), emptyThinking, emptyThinking)
}

func TestKeepaliveBlockClosesWithKeepaliveSignatureWhenOutputStarts(t *testing.T) {
	live := openCommittedByTimer(t, messageAdded, textDelta(0, "msg_1", "late"), itemDone(0, backendMessage("msg_1", "late")), completedEvent(""))
	live.stream.events(t, 2)
	close(live.release)
	wantSequence(t, live.stream.events(t, 7),
		signatureOut(0, keepaliveSig), blockStop(0),
		textStart(1), textDeltaOut(1, "late"), blockStop(1),
		messageDelta("end_turn", usage300), messageStop)
}

func TestKeepaliveBlockClosesBeforeToolUse(t *testing.T) {
	live := openCommittedByTimer(t, itemDone(0, callItem("call_1", "Read", `{}`)), completedEvent(""))
	live.stream.events(t, 2)
	close(live.release)
	wantSequence(t, live.stream.events(t, 4),
		signatureOut(0, keepaliveSig), blockStop(0),
		blockStart(1, `{"type":"tool_use","id":"call_1","name":"Read","input":{}}`),
		blockDelta(1, `{"type":"input_json_delta","partial_json":"{}"}`))
}

func TestKeepaliveBlockClosesBeforeMessageDelta(t *testing.T) {
	live := openCommittedByTimer(t, completedEvent(""))
	live.stream.events(t, 2)
	close(live.release)
	wantSequence(t, live.stream.events(t, 4), signatureOut(0, keepaliveSig), blockStop(0), messageDelta("end_turn", usage300), messageStop)
}

func TestOpenTextBlockGetsEmptyTextDelta(t *testing.T) {
	live := openLive(t, []string{messageAdded, textDelta(0, "msg_1", "partial")})
	live.stream.events(t, 3)
	live.env.clock.fireGeneration(t, deltaEvery, 3)
	wantSequence(t, live.stream.events(t, 1), textDeltaOut(0, ""))
}

func TestOpenThinkingBlockGetsEmptyThinkingDelta(t *testing.T) {
	live := openLive(t, []string{reasoningAdded})
	live.stream.events(t, 2)
	live.env.clock.fireGeneration(t, deltaEvery, 2)
	wantSequence(t, live.stream.events(t, 1), emptyThinking)
}

func TestKeepaliveBlockOpensBetweenItems(t *testing.T) {
	live := openLive(t, []string{itemDone(0, backendMessage("msg_1", "first"))})
	live.stream.events(t, 4)
	live.env.clock.fireGeneration(t, deltaEvery, 2)
	wantSequence(t, live.stream.events(t, 2), thinkingStart(1), thinkingDeltaOut(1, ""))
}

func TestPingEveryFifteenSecondsWithoutClientBytes(t *testing.T) {
	live := openLive(t, []string{messageAdded})
	live.stream.events(t, 2)
	live.env.clock.fire(t, 15*time.Second)
	live.env.clock.fire(t, 15*time.Second)
	wantSequence(t, live.stream.events(t, 2), `ping {"type":"ping"}`, `ping {"type":"ping"}`)
}

func (live *liveStream) waitForTextStart(t *testing.T) time.Time {
	t.Helper()
	wantSequence(t, live.stream.events(t, 2), messageStart("msg_TEST2"), textStart(0))
	live.env.clock.armed(t, pingEvery)
	return live.env.clock.armedGeneration(t, deltaEvery, 2)
}

func TestPingDoesNotPostponeTheContentDelta(t *testing.T) {
	live := openLive(t, []string{messageAdded})
	armed := live.waitForTextStart(t)
	clock := live.env.clock
	clock.advance(pingEvery)
	clock.fire(t, pingEvery)
	wantSequence(t, live.stream.events(t, 1), `ping {"type":"ping"}`)
	clock.armed(t, pingEvery)
	clock.advance(deltaEvery - pingEvery)
	if got := clock.fireGeneration(t, deltaEvery, 2); !got.Equal(armed) {
		t.Fatalf("content delta timer re-armed at %v, armed first at %v", got, armed)
	}
	wantSequence(t, live.stream.events(t, 1), textDeltaOut(0, ""))
}

func TestContentDeltaPostponesTheNextEmptyDelta(t *testing.T) {
	live := openLive(t, []string{messageAdded}, textDelta(0, "msg_1", "more"))
	live.waitForTextStart(t)
	live.env.clock.advance(30 * time.Second)
	close(live.release)
	wantSequence(t, live.stream.events(t, 1), textDeltaOut(0, "more"))
	if got := live.env.clock.armedGeneration(t, deltaEvery, 3); !got.Equal(testNow.Add(30 * time.Second)) {
		t.Fatalf("content delta timer re-armed at %v", got)
	}
}

func TestEmptyDeltaPostponesThePing(t *testing.T) {
	live := openLive(t, []string{messageAdded})
	live.waitForTextStart(t)
	live.env.clock.advance(deltaEvery)
	live.env.clock.fireGeneration(t, deltaEvery, 2)
	wantSequence(t, live.stream.events(t, 1), textDeltaOut(0, ""))
	if got := live.env.clock.armedGeneration(t, pingEvery, 2); !got.Equal(testNow.Add(deltaEvery)) {
		t.Fatalf("ping timer re-armed at %v", got)
	}
}

func TestKeepaliveCarrierIsNeverReplayed(t *testing.T) {
	if _, ok := carrierItem(keepaliveSig, "account", "gpt-6.3-astra"); ok {
		t.Fatal("keepalive signature accepted as a carrier")
	}
}
