package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

var version = "dev"

const (
	maxBodyBytes = 256 << 20
	maxMessage   = 200
	commitAfter  = 60 * time.Second
	pingEvery    = 15 * time.Second
	deltaEvery   = 60 * time.Second
	detachedCap  = 30 * time.Minute
	keepDetached = 10 * time.Minute
	recallFor    = 2 * time.Minute
	base62       = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
)

const threadNotFound = "{\"type\":\"error\",\"error\":{\"type\":\"not_found_error\",\"message\":\"No thread state was found for the requested `previous_message_id`. Replay the full conversation with `thread: {\\\"type\\\": \\\"create\\\"}` to start a new Thread.\",\"details\":{\"error_code\":\"thread_not_found\"}}}"

var (
	keepaliveSignature = carrierPrefix + base64.RawURLEncoding.EncodeToString([]byte(`{"v":1,"k":1}`))
	errNotFound        = &APIError{404, "not_found_error", "Not found."}
	errInvalidBody     = &APIError{400, "invalid_request_error", "Invalid Messages request body."}
	errDetachedCap     = &APIError{500, "api_error", "Astra request took longer than 30 minutes."}
	errCapReached      = errors.New("detached request cap reached")
)

type clock interface {
	Now() time.Time
	After(time.Duration) (<-chan time.Time, func())
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

func (realClock) After(d time.Duration) (<-chan time.Time, func()) {
	timer := time.NewTimer(d)
	return timer.C, func() { timer.Stop() }
}

func randomID(prefix string) string {
	var b strings.Builder
	b.WriteString(prefix)
	limit := big.NewInt(int64(len(base62)))
	for range 24 {
		n, _ := rand.Int(rand.Reader, limit)
		b.WriteByte(base62[n.Int64()])
	}
	return b.String()
}

type Gateway struct {
	ctx     context.Context
	auth    *AuthStore
	backend *Backend
	expand  mediaExpander
	clock   clock
	idle    time.Duration
	newID   func(string) string
	logger  *log.Logger

	mu      sync.Mutex
	limits  map[Identity]time.Time
	recalls map[requestKey]*recalled
	flights map[requestKey]*flight
}

type flight struct {
	reservation
	done   chan struct{}
	taken  chan struct{}
	result *bufferedResponse
	ok     bool
}

type reservation struct{ busy chan struct{} }

func (r *reservation) claim() <-chan struct{} {
	if r.busy != nil {
		return r.busy
	}
	r.busy = make(chan struct{})
	return nil
}

func (r *reservation) release() {
	close(r.busy)
	r.busy = nil
}

func finished(c chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

type bufferedResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (b *bufferedResponse) Header() http.Header { return b.header }

func (b *bufferedResponse) WriteHeader(status int) {
	if b.status == 0 {
		b.status = status
	}
}

func (b *bufferedResponse) Write(p []byte) (int, error) {
	b.WriteHeader(http.StatusOK)
	return b.body.Write(p)
}

func (b *bufferedResponse) writeTo(w http.ResponseWriter) error {
	for name, values := range b.header {
		w.Header()[name] = values
	}
	w.WriteHeader(b.status)
	if _, err := w.Write(b.body.Bytes()); err != nil {
		return err
	}
	return http.NewResponseController(w).Flush()
}

type requestKey struct {
	pin    Identity
	thread string
	body   [32]byte
}

type recalled struct {
	reservation
	at    time.Time
	reply failureReply
}

func NewGateway(ctx context.Context, auth *AuthStore, backend *Backend, expand mediaExpander) *Gateway {
	g := &Gateway{ctx: ctx, auth: auth, backend: backend, expand: expand, clock: realClock{}, idle: defaultIdle, newID: randomID, logger: log.Default(), limits: map[Identity]time.Time{}, recalls: map[requestKey]*recalled{}, flights: map[requestKey]*flight{}}
	context.AfterFunc(ctx, func() {
		g.mu.Lock()
		clear(g.recalls)
		g.mu.Unlock()
	})
	return g
}

func writeJSON(w http.ResponseWriter, status int, body []byte) error {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, err := w.Write(append(body, '\n'))
	return err
}

type errorBody struct {
	Type  string `json:"type"`
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

func errorJSON(kind, message string) []byte {
	body := errorBody{Type: "error"}
	body.Error.Type, body.Error.Message = kind, message
	return encodeJSON(body)
}

func writeFailure(w http.ResponseWriter, err *APIError) error {
	return writeJSON(w, err.Status, errorJSON(err.Kind, err.Message))
}

func writeReply(w http.ResponseWriter, reply failureReply) error {
	for name, values := range reply.header {
		w.Header()[name] = values
	}
	return writeFailure(w, reply.APIError)
}

func readBody(r *http.Request) ([]byte, error) {
	var reader io.Reader = r.Body
	if strings.EqualFold(r.Header.Get("Content-Encoding"), "gzip") {
		zr, err := gzip.NewReader(r.Body)
		if err != nil {
			return nil, errInvalidBody
		}
		defer zr.Close()
		reader = zr
	}
	body, err := io.ReadAll(io.LimitReader(reader, maxBodyBytes+1))
	if err != nil {
		return nil, errInvalidBody
	}
	if len(body) > maxBodyBytes {
		return nil, overflow(0)
	}
	return body, nil
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	arrived := g.clock.Now()
	w.Header().Set("request-id", g.newID("req_"))
	w.Header().Set("x-astra-version", version)
	pin, pinErr := g.auth.Pin()
	if pinErr == nil {
		w.Header().Set("x-astra-account", pin.Hash())
	}
	path := r.URL.Path
	if r.Method != http.MethodPost || path != "/v1/messages" && path != "/v1/messages/count_tokens" {
		writeFailure(w, errNotFound)
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeReply(w, classify(err, failureContext{now: g.clock.Now()}))
		return
	}
	parsed, ok := parseRequest(body)
	if !ok {
		writeFailure(w, errInvalidBody)
		return
	}
	req := parsed.Request
	if path == "/v1/messages/count_tokens" {
		writeJSON(w, http.StatusOK, encodeJSON(struct {
			InputTokens int `json:"input_tokens"`
		}{requestEstimate(req)}))
		return
	}
	if req.Thread != nil && req.Thread.Type == "continue" {
		writeJSON(w, http.StatusNotFound, []byte(threadNotFound))
		return
	}
	if pinErr == nil {
		pinErr = g.auth.Holds(pin)
	}
	g.messages(w, r, parsed, arrived, pin, pinErr)
}

func (g *Gateway) messages(w http.ResponseWriter, r *http.Request, parsed parsedRequest, arrived time.Time, pin Identity, pinErr error) {
	req := parsed.Request
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	x := &exchange{g: g, ctx: ctx, cancel: cancel, req: req, pin: pin, account: pin.Hash(), ids: requestIDsFor(r.Header.Get("x-astra-cache-key"), r.Header.Get("x-astra-loop-key"))}
	if req.Stream {
		x.commitC, x.stopCommit = g.clock.After(max(commitAfter-g.clock.Now().Sub(arrived), 0))
		defer x.stopCommit()
		x.sink = &sseSink{w: w, id: g.newID("msg_"), model: req.Model}
	} else {
		x.sink = &jsonSink{w: w, id: g.newID("msg_"), model: req.Model}
	}
	defer x.stopTimers()
	err := pinErr
	key := requestKey{x.pin, x.ids.Thread, parsed.hash}
	g.mu.Lock()
	g.expireRecalls()
	g.mu.Unlock()
	if err == nil {
		if !req.Stream && g.deliverRecalled(ctx, w, key) {
			return
		}
		if until, limited := g.limitedUntil(x.pin); limited {
			writeReply(w, usageLimited(until))
			return
		}
		if parsed.streamFalse && r.Header.Get("x-astra-detach") == "1" {
			g.detached(w, x, key)
			return
		}
		err = x.await(x.prepare)
	}
	if err == nil {
		err = x.run()
	}
	if err == nil {
		return
	}
	var writeErr *clientWriteError
	if r.Context().Err() != nil || errors.As(err, &writeErr) {
		g.logger.Printf("astra: client left before the response finished")
		return
	}
	reply := g.verdict(x, err)
	if x.sink.committed() && !reply.retryable() {
		g.remember(key, reply)
	}
	x.sink.fail(reply)
}

func (g *Gateway) remember(key requestKey, reply failureReply) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.expireRecalls()
	g.recalls[key] = &recalled{at: g.clock.Now(), reply: reply}
}

func (g *Gateway) expireRecalls() {
	now := g.clock.Now()
	for k, entry := range g.recalls {
		if now.Sub(entry.at) >= recallFor {
			delete(g.recalls, k)
		}
	}
}

func (g *Gateway) deliverRecalled(ctx context.Context, w http.ResponseWriter, key requestKey) bool {
	for {
		g.mu.Lock()
		g.expireRecalls()
		entry := g.recalls[key]
		if entry == nil {
			g.mu.Unlock()
			return false
		}
		wait := entry.claim()
		g.mu.Unlock()
		if wait == nil {
			delivered := writeReply(w, entry.reply) == nil && http.NewResponseController(w).Flush() == nil
			g.mu.Lock()
			if delivered && g.recalls[key] == entry {
				delete(g.recalls, key)
			}
			entry.release()
			g.mu.Unlock()
			return true
		}
		select {
		case <-wait:
		case <-ctx.Done():
			return true
		}
	}
}

func (g *Gateway) detached(w http.ResponseWriter, x *exchange, key requestKey) {
	client := x.ctx
	for {
		g.mu.Lock()
		f := g.flights[key]
		if f == nil {
			f = &flight{done: make(chan struct{}), taken: make(chan struct{})}
			g.flights[key] = f
			own := *x
			go g.fly(key, f, &own)
		}
		kept := finished(f.done)
		var wait <-chan struct{}
		if kept {
			wait = f.claim()
		}
		g.mu.Unlock()
		switch {
		case !kept:
			g.attend(w, client, key, f)
			return
		case wait == nil:
			delivered := f.result.writeTo(w) == nil
			g.mu.Lock()
			if delivered {
				g.drop(key, f)
			}
			f.release()
			g.mu.Unlock()
			return
		}
		select {
		case <-wait:
		case <-client.Done():
			return
		}
	}
}

func (g *Gateway) attend(w http.ResponseWriter, client context.Context, key requestKey, f *flight) {
	select {
	case <-f.done:
		if f.result.writeTo(w) == nil && f.ok {
			g.take(key, f)
		}
	case <-client.Done():
		g.logger.Printf("astra: client left a detached request; it keeps running")
	}
}

func (g *Gateway) take(key requestKey, f *flight) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.drop(key, f)
}

func (g *Gateway) drop(key requestKey, f *flight) {
	if g.flights[key] == f {
		delete(g.flights, key)
		close(f.taken)
	}
}

func (g *Gateway) fly(key requestKey, f *flight, x *exchange) {
	ctx, cancel := context.WithCancelCause(g.ctx)
	capC, stopCap := g.clock.After(detachedCap)
	go func() {
		select {
		case <-capC:
			cancel(errCapReached)
		case <-ctx.Done():
		}
	}()
	buffer := &bufferedResponse{header: http.Header{}}
	x.ctx, x.cancel = ctx, func() { cancel(context.Canceled) }
	x.sink = &jsonSink{w: buffer, id: g.newID("msg_"), model: x.req.Model}
	err := x.await(x.prepare)
	if err == nil {
		err = x.run()
	}
	stopCap()
	if err != nil {
		reply := g.verdict(x, err)
		if errors.Is(context.Cause(ctx), errCapReached) {
			reply = failureReply{APIError: errDetachedCap}
		}
		x.sink.fail(reply)
	}
	cancel(context.Canceled)
	g.mu.Lock()
	f.result, f.ok = buffer, err == nil
	if !f.ok && g.flights[key] == f {
		delete(g.flights, key)
	}
	close(f.done)
	g.mu.Unlock()
	if !f.ok {
		return
	}
	keepC, stopKeep := g.clock.After(keepDetached)
	select {
	case <-keepC:
		g.take(key, f)
	case <-g.ctx.Done():
		stopKeep()
		g.take(key, f)
	case <-f.taken:
		stopKeep()
	}
}

func (g *Gateway) verdict(x *exchange, err error) failureReply {
	reply := classify(err, failureContext{estimate: x.estimate, model: x.req.Model, now: g.clock.Now()})
	reply.APIError = &APIError{reply.Status, reply.Kind, g.clean(reply.Message)}
	if !reply.limit.IsZero() {
		g.mu.Lock()
		g.limits[x.pin] = reply.limit
		g.mu.Unlock()
	}
	g.logger.Printf("astra: %d %s", reply.Status, reply.Kind)
	return reply
}

func (g *Gateway) clean(message string) string {
	printable := strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e {
			return -1
		}
		return r
	}, message)
	cleaned := g.auth.Redact(printable)
	return cleaned[:min(len(cleaned), maxMessage)]
}

func (g *Gateway) limitedUntil(pin Identity) (time.Time, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	until, limited := g.limits[pin]
	if limited && !g.clock.Now().Before(until) {
		delete(g.limits, pin)
		return time.Time{}, false
	}
	return until, limited
}

type exchange struct {
	g          *Gateway
	ctx        context.Context
	cancel     context.CancelFunc
	req        Request
	estimate   int
	pin        Identity
	account    string
	shape      modelShape
	tr         translation
	ids        requestIDs
	sink       messageSink
	commitC    <-chan time.Time
	stopCommit func()
	pingC      <-chan time.Time
	pingStop   func()
	deltaC     <-chan time.Time
	deltaStop  func()
	live       bool
}

func stopTimer(stop func()) {
	if stop != nil {
		stop()
	}
}

func (x *exchange) stopTimers() {
	stopTimer(x.pingStop)
	stopTimer(x.deltaStop)
}

func (x *exchange) armPing() {
	stopTimer(x.pingStop)
	x.pingC, x.pingStop = x.g.clock.After(pingEvery)
}

func (x *exchange) armDelta() {
	stopTimer(x.deltaStop)
	x.deltaC, x.deltaStop = x.g.clock.After(deltaEvery)
}

func (x *exchange) watchLiveness() {
	if !x.live {
		if !x.sink.committed() {
			return
		}
		x.live = true
		x.sink.wrote()
		x.sink.contentDelta()
		if x.commitC != nil {
			x.stopCommit()
			x.commitC = nil
		}
		x.armPing()
		x.armDelta()
		return
	}
	if x.sink.wrote() {
		x.armPing()
	}
	if x.sink.contentDelta() {
		x.armDelta()
	}
}

func (x *exchange) prepare() error {
	x.estimate = requestEstimate(x.req)
	var err error
	if x.shape, err = x.g.backend.Shape(x.ctx, x.pin, x.req.Model); err != nil {
		return err
	}
	if x.tr, err = translate(x.ctx, x.req, x.account, x.shape.Lite, x.g.expand); err != nil {
		return err
	}
	if x.tr.Dropped > 0 {
		x.g.logger.Printf("astra: dropped %d thinking blocks", x.tr.Dropped)
	}
	return nil
}

func (x *exchange) await(work func() error) error {
	done := make(chan error, 1)
	go func() { done <- work() }()
	for {
		var err error
		select {
		case err := <-done:
			return err
		case <-x.ctx.Done():
			<-done
			return x.ctx.Err()
		case <-x.commitC:
			err = x.commitNow()
		case <-x.pingC:
			err = x.pingNow()
		case <-x.deltaC:
			err = x.keepaliveNow()
		}
		if err != nil {
			x.cancel()
			<-done
			return err
		}
	}
}

func (x *exchange) commitNow() error {
	x.commitC = nil
	if err := x.sink.commitIdle(); err != nil {
		return err
	}
	x.watchLiveness()
	return nil
}

func (x *exchange) pingNow() error {
	if err := x.sink.ping(); err != nil {
		return err
	}
	x.watchLiveness()
	return nil
}

func (x *exchange) keepaliveNow() error {
	if err := x.sink.keepalive(); err != nil {
		return err
	}
	x.watchLiveness()
	return nil
}

func (x *exchange) step(input []json.RawMessage) (streamState, *responseStream, error) {
	var stream *backendStream
	var body []byte
	err := x.await(func() (err error) {
		body = requestBody(x.req.Model, x.shape, x.tr, input, x.ids.Cache)
		stream, err = x.g.backend.Open(x.ctx, x.pin, x.ids, x.shape.Lite, body, x.g.idle)
		return err
	})
	if stream != nil {
		defer stream.close()
	}
	if err != nil {
		var failure *backendFailure
		if errors.As(err, &failure) && refreshesModels(failure) {
			x.g.backend.staleModels(x.pin)
		}
		return streaming, nil, withTool(err, body)
	}
	rs := newResponseStream(x.sink, x.account, x.req.Model)
	state, err := x.consume(stream, rs)
	return state, rs, withTool(err, body)
}

func (x *exchange) run() error {
	input := x.tr.Input
	output := 0
	for n := 0; ; n++ {
		if n > maxContinuations {
			return errContinuations
		}
		state, rs, err := x.step(input)
		if err != nil {
			return err
		}
		for reason, count := range rs.removed {
			x.g.logger.Printf("astra: backend removed %d reasoning items (%s)", count, reason)
		}
		if rs.usage != nil {
			output += rs.usage.OutputTokens
		} else {
			output += max(1, rs.outBytes/4)
		}
		if state == completed {
			usage := anthropicUsage{Input: x.estimate, Output: output}
			if u := rs.usage; u != nil {
				usage.Input = max(u.InputTokens-u.InputDetails.Cached-u.InputDetails.Write, 0)
				usage.CacheRead, usage.CacheWrite = u.InputDetails.Cached, u.InputDetails.Write
			}
			return x.sink.finish(stopReason(rs), usage)
		}
		input = append(append([]json.RawMessage{}, input...), rs.appended...)
	}
}

func withTool(err error, body []byte) error {
	var failure *backendFailure
	if errors.As(err, &failure) {
		failure.nameTool(body)
	}
	return err
}

func stopReason(rs *responseStream) string {
	if len(rs.calls) > 0 {
		return "tool_use"
	}
	return "end_turn"
}

func (x *exchange) consume(stream *backendStream, rs *responseStream) (streamState, error) {
	items := make(chan sseItem)
	failed := make(chan error, 1)
	done := make(chan struct{})
	defer close(done)
	go func() {
		reader := newSSEReader(stream.body)
		for {
			item, err := reader.next()
			if err != nil {
				failed <- err
				return
			}
			stream.touch()
			select {
			case items <- item:
			case <-done:
				return
			}
		}
	}()
	for {
		select {
		case <-x.ctx.Done():
			return streaming, x.ctx.Err()
		case item := <-items:
			if item.comment {
				continue
			}
			state, err := rs.handle(item.data)
			if err != nil || state != streaming {
				return state, err
			}
			x.watchLiveness()
		case err := <-failed:
			switch {
			case x.ctx.Err() != nil:
				return streaming, x.ctx.Err()
			case errors.Is(err, io.EOF):
				return streaming, rs.ended(errEOF)
			case errors.Is(context.Cause(stream.ctx), errIdle):
				return streaming, rs.ended(errIdle)
			}
			return streaming, rs.ended(errStreamCut)
		case <-x.commitC:
			if err := x.commitNow(); err != nil {
				return streaming, err
			}
		case <-x.pingC:
			if err := x.pingNow(); err != nil {
				return streaming, err
			}
		case <-x.deltaC:
			if err := x.keepaliveNow(); err != nil {
				return streaming, err
			}
		}
	}
}

type anthropicUsage struct {
	Input      int `json:"input_tokens"`
	Output     int `json:"output_tokens"`
	CacheRead  int `json:"cache_read_input_tokens"`
	CacheWrite int `json:"cache_creation_input_tokens"`
}

type clientWriteError struct{ err error }

func (e *clientWriteError) Error() string { return "client write failed: " + e.err.Error() }

type messageSink interface {
	streamSink
	commit() error
	commitIdle() error
	committed() bool
	keepalive() error
	contentDelta() bool
	ping() error
	wrote() bool
	finish(stop string, usage anthropicUsage) error
	fail(reply failureReply)
}

type messageJSON struct {
	ID           string         `json:"id"`
	Type         string         `json:"type"`
	Role         string         `json:"role"`
	Model        string         `json:"model"`
	Content      []any          `json:"content"`
	StopReason   *string        `json:"stop_reason"`
	StopSequence *string        `json:"stop_sequence"`
	Usage        anthropicUsage `json:"usage"`
}

type thinkingBlock struct {
	Type      string `json:"type"`
	Thinking  string `json:"thinking"`
	Signature string `json:"signature"`
}

type textBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type toolUseBlock struct {
	Type  string          `json:"type"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

type sseSink struct {
	w         http.ResponseWriter
	id        string
	model     string
	index     int
	openKind  string
	holding   bool
	started   bool
	written   bool
	delivered bool
}

type indexed struct {
	Type  string `json:"type"`
	Index int    `json:"index"`
}

func (s *sseSink) send(name string, payload []byte) error {
	if _, err := fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", name, payload); err != nil {
		return &clientWriteError{err}
	}
	if err := http.NewResponseController(s.w).Flush(); err != nil {
		return &clientWriteError{err}
	}
	s.written = true
	return nil
}

func (s *sseSink) committed() bool { return s.started }

func (s *sseSink) wrote() bool {
	w := s.written && s.started
	s.written = false
	return w
}

func (s *sseSink) commit() error {
	if s.started {
		return nil
	}
	s.started = true
	h := s.w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	s.w.WriteHeader(http.StatusOK)
	return s.send("message_start", encodeJSON(struct {
		Type    string      `json:"type"`
		Message messageJSON `json:"message"`
	}{"message_start", messageJSON{ID: s.id, Type: "message", Role: "assistant", Model: s.model, Content: []any{}}}))
}

func (s *sseSink) event(name string, payload any) error {
	if err := s.commit(); err != nil {
		return err
	}
	return s.send(name, encodeJSON(payload))
}

func (s *sseSink) commitIdle() error {
	if s.started {
		return nil
	}
	if err := s.commit(); err != nil {
		return err
	}
	return s.openKeepalive()
}

func (s *sseSink) openKeepalive() error {
	if err := s.start("thinking"); err != nil {
		return err
	}
	s.holding = true
	return nil
}

func (s *sseSink) closeKeepalive() error {
	if !s.holding {
		return nil
	}
	s.holding = false
	if err := s.signature(keepaliveSignature); err != nil {
		return err
	}
	return s.close()
}

func (s *sseSink) keepalive() error {
	if s.openKind == "" {
		if err := s.openKeepalive(); err != nil {
			return err
		}
	}
	return s.delta(s.openKind, "")
}

func (s *sseSink) contentDelta() bool {
	d := s.delivered
	s.delivered = false
	return d
}

func (s *sseSink) open(kind string) error {
	if err := s.closeKeepalive(); err != nil {
		return err
	}
	return s.start(kind)
}

func (s *sseSink) start(kind string) error {
	var block any = textBlock{Type: "text"}
	if kind == "thinking" {
		block = thinkingBlock{Type: "thinking"}
	}
	s.openKind = kind
	return s.event("content_block_start", struct {
		indexed
		Block any `json:"content_block"`
	}{indexed{"content_block_start", s.index}, block})
}

func (s *sseSink) blockDelta(delta any) error {
	return s.event("content_block_delta", struct {
		indexed
		Delta any `json:"delta"`
	}{indexed{"content_block_delta", s.index}, delta})
}

func (s *sseSink) delta(kind, text string) error {
	s.delivered = true
	if kind == "thinking" {
		return s.blockDelta(struct {
			Type     string `json:"type"`
			Thinking string `json:"thinking"`
		}{"thinking_delta", text})
	}
	return s.blockDelta(struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}{"text_delta", text})
}

func (s *sseSink) signature(sig string) error {
	return s.blockDelta(struct {
		Type      string `json:"type"`
		Signature string `json:"signature"`
	}{"signature_delta", sig})
}

func (s *sseSink) close() error {
	err := s.event("content_block_stop", indexed{"content_block_stop", s.index})
	s.index++
	s.openKind = ""
	return err
}

func (s *sseSink) tool(id, name string, input json.RawMessage) error {
	if err := s.closeKeepalive(); err != nil {
		return err
	}
	err := s.event("content_block_start", struct {
		indexed
		Block toolUseBlock `json:"content_block"`
	}{indexed{"content_block_start", s.index}, toolUseBlock{"tool_use", id, name, json.RawMessage("{}")}})
	if err == nil {
		err = s.blockDelta(struct {
			Type    string `json:"type"`
			Partial string `json:"partial_json"`
		}{"input_json_delta", string(input)})
	}
	if err == nil {
		err = s.close()
	}
	return err
}

func (s *sseSink) ping() error {
	return s.event("ping", struct {
		Type string `json:"type"`
	}{"ping"})
}

func (s *sseSink) finish(stop string, usage anthropicUsage) error {
	if err := s.closeKeepalive(); err != nil {
		return err
	}
	err := s.event("message_delta", struct {
		Type  string `json:"type"`
		Delta struct {
			StopReason   string  `json:"stop_reason"`
			StopSequence *string `json:"stop_sequence"`
		} `json:"delta"`
		Usage anthropicUsage `json:"usage"`
	}{Type: "message_delta", Delta: struct {
		StopReason   string  `json:"stop_reason"`
		StopSequence *string `json:"stop_sequence"`
	}{StopReason: stop}, Usage: usage})
	if err == nil {
		err = s.event("message_stop", struct {
			Type string `json:"type"`
		}{"message_stop"})
	}
	return err
}

func (s *sseSink) fail(reply failureReply) {
	if !s.started {
		writeReply(s.w, reply)
		return
	}
	kind := reply.Kind
	if !reply.retryable() {
		kind = "invalid_request_error"
	}
	s.send("error", errorJSON(kind, reply.Message))
}

type jsonSink struct {
	w       http.ResponseWriter
	id      string
	model   string
	content []any
	kind    string
	text    strings.Builder
	sig     string
}

func (s *jsonSink) commit() error      { return nil }
func (s *jsonSink) commitIdle() error  { return nil }
func (s *jsonSink) committed() bool    { return false }
func (s *jsonSink) keepalive() error   { return nil }
func (s *jsonSink) contentDelta() bool { return false }
func (s *jsonSink) ping() error        { return nil }
func (s *jsonSink) wrote() bool        { return false }

func (s *jsonSink) open(kind string) error {
	s.kind, s.sig = kind, ""
	s.text.Reset()
	return nil
}

func (s *jsonSink) delta(_, text string) error {
	s.text.WriteString(text)
	return nil
}

func (s *jsonSink) signature(sig string) error {
	s.sig = sig
	return nil
}

func (s *jsonSink) close() error {
	if s.kind == "thinking" {
		s.content = append(s.content, thinkingBlock{"thinking", s.text.String(), s.sig})
	} else {
		s.content = append(s.content, textBlock{"text", s.text.String()})
	}
	return nil
}

func (s *jsonSink) tool(id, name string, input json.RawMessage) error {
	s.content = append(s.content, toolUseBlock{"tool_use", id, name, input})
	return nil
}

func (s *jsonSink) finish(stop string, usage anthropicUsage) error {
	content := s.content
	if content == nil {
		content = []any{}
	}
	writeJSON(s.w, http.StatusOK, encodeJSON(messageJSON{ID: s.id, Type: "message", Role: "assistant", Model: s.model, Content: content, StopReason: &stop, Usage: usage}))
	return nil
}

func (s *jsonSink) fail(reply failureReply) {
	writeReply(s.w, reply)
}

type parsedRequest struct {
	Request
	hash        [32]byte
	streamFalse bool
}

func parseRequest(body []byte) (parsedRequest, bool) {
	var p parsedRequest
	members, err := parseJSONObject(body)
	if err != nil {
		return p, false
	}
	fields := map[string]any{
		"model": &p.Model, "system": &p.System, "messages": &p.Messages, "tools": &p.Tools,
		"tool_choice": &p.ToolChoice, "output_config": &p.OutputConfig, "stream": &p.Stream, "thread": &p.Thread,
	}
	h := sha256.New()
	for _, m := range members {
		compact, ok := compactJSON(m.Value)
		if !ok {
			return p, false
		}
		if target, known := fields[m.Key]; known && json.Unmarshal(m.Value, target) != nil {
			return p, false
		}
		switch m.Key {
		case "stream":
			p.streamFalse = string(compact) == "false"
			continue
		case "system":
			compact = withoutBillingBlock(compact)
		}
		h.Write(encodeJSON(m.Key))
		h.Write([]byte{':'})
		h.Write(compact)
		h.Write([]byte{','})
	}
	copy(p.hash[:], h.Sum(nil))
	return p, true
}

func withoutBillingBlock(system json.RawMessage) json.RawMessage {
	var items []json.RawMessage
	if json.Unmarshal(system, &items) != nil {
		return system
	}
	for i, item := range items {
		fields, _ := exactObject(item)
		if text, _ := fields.text("text"); strings.HasPrefix(strings.TrimSpace(text), "x-anthropic-billing-header") {
			return encodeJSON(slices.Delete(items, i, i+1))
		}
	}
	return system
}
