package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	cliVersion       = "0.177.4"
	codexBaseURL     = "https://chatgpt.com/backend-api/codex"
	codexOriginator  = "codex_cli_rs"
	modelsTTL        = time.Hour
	modelsTimeout    = 30 * time.Second
	maxErrorBody     = 64 << 10
	defaultIdle      = 300 * time.Second
	maxContinuations = 8
)

var (
	idNamespace    = [16]byte{0x3f, 0x0e, 0x6c, 0x52, 0x8a, 0x41, 0x4d, 0x2b, 0x9c, 0x17, 0x5e, 0xa0, 0x63, 0xd4, 0x1b, 0x7f}
	codexUserAgent = codexOriginator + "/" + cliVersion + " (Linux " + kernelRelease() + "; " + rustArch() + ") unknown"
)

func backendBaseURL() string {
	if os.Getenv("ASTRA_LIVECHECK") == "1" && os.Getenv("ASTRA_BACKEND_URL") != "" {
		return os.Getenv("ASTRA_BACKEND_URL")
	}
	return codexBaseURL
}

func kernelRelease() string {
	var name syscall.Utsname
	if syscall.Uname(&name) != nil {
		return ""
	}
	var release strings.Builder
	for _, c := range name.Release {
		if c == 0 {
			break
		}
		release.WriteByte(byte(c))
	}
	return release.String()
}

func rustArch() string {
	switch runtime.GOARCH {
	case "amd64":
		return "x86_64"
	case "arm64":
		return "aarch64"
	}
	return runtime.GOARCH
}

func uuidFrom(namespace [16]byte, name string) string {
	h := sha1.New()
	h.Write(namespace[:])
	h.Write([]byte(name))
	var u [16]byte
	copy(u[:], h.Sum(nil))
	u[6] = u[6]&0x0f | 0x50
	u[8] = u[8]&0x3f | 0x80
	return formatUUID(u)
}

func uuidV5(name string) string { return uuidFrom(idNamespace, name) }

func randomUUID() string {
	var u [16]byte
	rand.Read(u[:])
	u[6] = u[6]&0x0f | 0x40
	u[8] = u[8]&0x3f | 0x80
	return formatUUID(u)
}

func formatUUID(u [16]byte) string {
	s := hex.EncodeToString(u[:])
	return s[:8] + "-" + s[8:12] + "-" + s[12:16] + "-" + s[16:20] + "-" + s[20:]
}

type requestIDs struct {
	Cache  string
	Thread string
}

func requestIDsFor(cacheKey, loopKey string) requestIDs {
	random := ""
	id := func(key string) string {
		if key != "" {
			return uuidV5(key)
		}
		if random == "" {
			random = randomUUID()
		}
		return random
	}
	return requestIDs{Cache: id(cacheKey), Thread: id(loopKey)}
}

type modelShape struct {
	Slug      string
	Lite      bool
	Summary   bool
	Verbosity string
}

type modelEntry struct {
	list   map[string]modelShape
	read   time.Time
	stale  bool
	flight chan struct{}
	err    error
}

type Backend struct {
	ctx    context.Context
	auth   *AuthStore
	client *http.Client
	base   string
	now    func() time.Time

	mu     sync.Mutex
	models map[Identity]*modelEntry
}

func NewBackend(ctx context.Context, auth *AuthStore, client *http.Client, base string) *Backend {
	return &Backend{ctx: ctx, auth: auth, client: client, base: strings.TrimRight(base, "/"), now: time.Now, models: map[Identity]*modelEntry{}}
}

func setAccountHeaders(h http.Header, creds Credentials) {
	h.Set("Authorization", "Bearer "+creds.AccessToken)
	h.Set("Chatgpt-Account-Id", creds.AccountID)
	if creds.Fedramp {
		h.Set("X-Openai-Fedramp", "true")
	}
	h.Set("Originator", codexOriginator)
	h.Set("User-Agent", codexUserAgent)
	h.Set("Version", cliVersion)
}

func (b *Backend) Shape(ctx context.Context, pin Identity, slug string) (modelShape, error) {
	for attempt := 0; ; attempt++ {
		list, fresh, err := b.modelList(ctx, pin, attempt > 0)
		if err != nil {
			return modelShape{}, err
		}
		if shape, ok := list[slug]; ok {
			return shape, nil
		}
		if fresh || attempt > 0 {
			return modelShape{}, modelUnavailable(slug)
		}
	}
}

func (b *Backend) staleModels(pin Identity) {
	b.mu.Lock()
	if entry := b.models[pin]; entry != nil {
		entry.stale = true
	}
	b.mu.Unlock()
}

func (b *Backend) modelList(ctx context.Context, pin Identity, force bool) (map[string]modelShape, bool, error) {
	b.mu.Lock()
	entry := b.models[pin]
	if entry == nil {
		entry = &modelEntry{}
		b.models[pin] = entry
	}
	if entry.list != nil && !entry.stale && !force && b.now().Sub(entry.read) < modelsTTL {
		list := entry.list
		b.mu.Unlock()
		return list, false, nil
	}
	flight := entry.flight
	if flight == nil {
		flight = make(chan struct{})
		entry.flight = flight
		go b.readModels(pin, entry, flight)
	}
	b.mu.Unlock()
	select {
	case <-flight:
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if entry.list == nil || entry.err != nil && !classify(entry.err, failureContext{now: b.now()}).retryable() {
		return nil, false, entry.err
	}
	return entry.list, entry.err == nil, nil
}

func (b *Backend) readModels(pin Identity, entry *modelEntry, flight chan struct{}) {
	ctx, cancel := context.WithTimeout(b.ctx, modelsTimeout)
	defer cancel()
	list, err := b.fetchModels(ctx, pin)
	b.mu.Lock()
	entry.err = err
	if err == nil {
		entry.list, entry.read, entry.stale = list, b.now(), false
	}
	entry.flight = nil
	b.mu.Unlock()
	close(flight)
}

func (b *Backend) fetchModels(ctx context.Context, pin Identity) (map[string]modelShape, error) {
	resp, err := b.auth.Send(ctx, pin, func(creds Credentials) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.base+"/models?client_version="+cliVersion, nil)
		if err != nil {
			return nil, err
		}
		setAccountHeaders(req.Header, creds)
		return b.client.Do(req)
	})
	if err != nil {
		return nil, transportFailure(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, readHTTPFailure(resp)
	}
	var wire struct {
		Models *[]struct {
			Slug             string  `json:"slug"`
			Lite             *bool   `json:"use_responses_lite"`
			Summary          *bool   `json:"supports_reasoning_summary_parameter"`
			SupportVerbosity *bool   `json:"support_verbosity"`
			DefaultVerbosity *string `json:"default_verbosity"`
		} `json:"models"`
	}
	if json.NewDecoder(resp.Body).Decode(&wire) != nil || wire.Models == nil {
		return nil, errModelsUnreadable
	}
	list := map[string]modelShape{}
	for _, m := range *wire.Models {
		shape := modelShape{Slug: m.Slug, Lite: flagOr(m.Lite, false), Summary: flagOr(m.Summary, true)}
		if flagOr(m.SupportVerbosity, false) && m.DefaultVerbosity != nil {
			shape.Verbosity = *m.DefaultVerbosity
		}
		list[m.Slug] = shape
	}
	return list, nil
}

func flagOr(value *bool, absent bool) bool {
	if value == nil {
		return absent
	}
	return *value
}

type backendStream struct {
	ctx    context.Context
	body   io.ReadCloser
	timer  *time.Timer
	idle   time.Duration
	cancel context.CancelCauseFunc
}

func (s *backendStream) touch() { s.timer.Reset(s.idle) }

func (s *backendStream) close() {
	s.timer.Stop()
	s.cancel(context.Canceled)
	if s.body != nil {
		s.body.Close()
	}
}

func (b *Backend) Open(parent context.Context, pin Identity, ids requestIDs, lite bool, body []byte, idle time.Duration) (*backendStream, error) {
	ctx, cancel := context.WithCancelCause(parent)
	stream := &backendStream{ctx: ctx, idle: idle, cancel: cancel}
	stream.timer = time.AfterFunc(time.Hour, func() { cancel(errIdle) })
	stream.timer.Stop()
	trace := &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { stream.touch() }}
	resp, err := b.auth.Send(ctx, pin, func(creds Credentials) (*http.Response, error) {
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodPost, b.base+"/responses", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		h := req.Header
		setAccountHeaders(h, creds)
		h.Set("Accept", "text/event-stream")
		h.Set("Content-Type", "application/json")
		h.Set("Session-Id", ids.Cache)
		h.Set("Thread-Id", ids.Thread)
		h.Set("X-Client-Request-Id", ids.Thread)
		if lite {
			h.Set("X-Openai-Internal-Codex-Responses-Lite", "true")
		}
		return b.client.Do(req)
	})
	if err != nil {
		stream.close()
		if errors.Is(context.Cause(ctx), errIdle) {
			return nil, errIdle
		}
		return nil, transportFailure(err)
	}
	stream.body = resp.Body
	if resp.StatusCode != http.StatusOK {
		failure := readHTTPFailure(resp)
		stream.close()
		return nil, failure
	}
	return stream, nil
}

type backendBody struct {
	Model             string            `json:"model"`
	Stream            bool              `json:"stream"`
	Input             []json.RawMessage `json:"input"`
	Tools             json.RawMessage   `json:"tools,omitempty"`
	ToolChoice        string            `json:"tool_choice"`
	ParallelToolCalls bool              `json:"parallel_tool_calls"`
	Reasoning         reasoningOptions  `json:"reasoning"`
	Store             bool              `json:"store"`
	StreamOptions     *streamOptions    `json:"stream_options,omitempty"`
	Include           []string          `json:"include"`
	PromptCacheKey    string            `json:"prompt_cache_key"`
	Text              *textOptions      `json:"text,omitempty"`
}

type reasoningOptions struct {
	Effort  string `json:"effort"`
	Summary string `json:"summary,omitempty"`
	Context string `json:"context,omitempty"`
}

type streamOptions struct {
	Delivery string `json:"reasoning_summary_delivery"`
}

type textOptions struct {
	Verbosity string          `json:"verbosity,omitempty"`
	Format    *responseFormat `json:"format,omitempty"`
}

type responseFormat struct {
	Type   string          `json:"type"`
	Name   string          `json:"name"`
	Strict bool            `json:"strict"`
	Schema json.RawMessage `json:"schema"`
}

func requestBody(model string, shape modelShape, tr translation, input []json.RawMessage, cacheID string) []byte {
	body := backendBody{
		Model: model, Stream: true, ToolChoice: tr.Choice, Reasoning: reasoningOptions{Effort: tr.Effort},
		Include: []string{"reasoning.encrypted_content"}, PromptCacheKey: cacheID,
	}
	if shape.Lite {
		body.Reasoning.Context = "all_turns"
		if len(tr.Tools) > 0 {
			body.Input = append(body.Input, additionalTools(tr.Tools))
		}
	} else {
		body.Tools = encodeJSON(append(append([]json.RawMessage{}, tr.Tools...), tr.Late...))
	}
	body.Input = append(body.Input, input...)
	if body.Input == nil {
		body.Input = []json.RawMessage{}
	}
	if shape.Summary {
		body.Reasoning.Summary = "auto"
		body.StreamOptions = &streamOptions{Delivery: "sequential_cutoff"}
	}
	if shape.Verbosity != "" || tr.Format != nil {
		body.Text = &textOptions{Verbosity: shape.Verbosity}
		if tr.Format != nil {
			body.Text.Format = &responseFormat{Type: "json_schema", Name: "codex_output_schema", Strict: true, Schema: tr.Format}
		}
	}
	return encodeJSON(body)
}

type sseItem struct {
	comment bool
	data    string
}

type sseReader struct {
	reader  *bufio.Reader
	data    []string
	pending bool
	done    bool
}

func newSSEReader(body io.Reader) *sseReader {
	return &sseReader{reader: bufio.NewReader(body)}
}

func (s *sseReader) next() (sseItem, error) {
	for !s.done {
		line, err := s.reader.ReadString('\n')
		if err != nil {
			if !errors.Is(err, io.EOF) {
				return sseItem{}, err
			}
			s.done = true
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			if item, ok := s.dispatch(); ok {
				return item, nil
			}
			continue
		}
		if comment, ok := strings.CutPrefix(line, ":"); ok {
			return sseItem{comment: true, data: comment}, nil
		}
		name, value, _ := strings.Cut(line, ":")
		if name == "data" {
			s.data = append(s.data, strings.TrimPrefix(value, " "))
			s.pending = true
		}
	}
	if item, ok := s.dispatch(); ok {
		return item, nil
	}
	return sseItem{}, io.EOF
}

func (s *sseReader) dispatch() (sseItem, bool) {
	if !s.pending {
		return sseItem{}, false
	}
	item := sseItem{data: strings.Join(s.data, "\n")}
	s.data, s.pending = nil, false
	return item, true
}

type streamSink interface {
	open(kind string) error
	delta(kind, text string) error
	signature(sig string) error
	close() error
	tool(id, name string, input json.RawMessage) error
}

type streamState int

const (
	streaming streamState = iota
	completed
	continuing
)

type backendEvent struct {
	Type         string
	OutputIndex  *int
	ItemID       string
	SummaryIndex int
	Text         string
	Delta        string
	Item         json.RawMessage
}

var terminalTypes = []string{"response.completed", "response.failed", "response.incomplete", "error"}

func terminalKind(members jsonObject) (string, bool) {
	kind, terminal, types := "", false, 0
	for _, m := range members {
		if m.Key != "type" {
			continue
		}
		types++
		if t, ok := textOf(m.Value); ok && slices.Contains(terminalTypes, t) {
			kind, terminal = t, true
		}
	}
	if types > 1 {
		kind = ""
	}
	return kind, terminal
}

func decodeEvent(members jsonObject) (backendEvent, bool) {
	var ev backendEvent
	fields, _ := uniqueFields(members)
	if !fields.decode("type", &ev.Type) {
		return ev, false
	}
	ok := fields.decode("output_index", &ev.OutputIndex) && fields.decode("item_id", &ev.ItemID) &&
		fields.decode("summary_index", &ev.SummaryIndex) && fields.decode("text", &ev.Text) && fields.decode("delta", &ev.Delta)
	ev.Item = fields["item"]
	return ev, ok
}

type backendItem struct {
	ID        string
	Type      string
	CallID    string
	Name      string
	Arguments string
	Content   []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	Summary []struct {
		Text string `json:"text"`
	}
}

func decodeItem(raw json.RawMessage) (backendItem, bool) {
	var item backendItem
	fields, ok := exactObject(raw)
	if !ok || !fields.decode("type", &item.Type) {
		return item, false
	}
	switch item.Type {
	case "function_call":
		var named, called, argued bool
		item.CallID, called = fields.text("call_id")
		item.Name, named = fields.text("name")
		item.Arguments, argued = fields.text("arguments")
		ok = called && named && argued && item.CallID != "" && item.Name != ""
	case "message":
		ok = fields.decode("content", &item.Content)
	case "reasoning":
		ok = fields.decode("summary", &item.Summary)
	default:
		return item, true
	}
	identified := fields.decode("id", &item.ID)
	return item, ok && identified
}

type backendUsage struct {
	InputTokens  int `json:"input_tokens"`
	InputDetails struct {
		Cached int `json:"cached_tokens"`
		Write  int `json:"cache_write_tokens"`
	} `json:"input_tokens_details"`
	OutputTokens int `json:"output_tokens"`
}

type outputItem struct {
	kind       string
	id         string
	identified bool
	opened     bool
	done       bool
	streamed   strings.Builder
	sent       map[int]bool
}

type toolCall struct {
	id, name string
	input    json.RawMessage
}

type responseStream struct {
	sink       streamSink
	account    string
	model      string
	items      map[int]*outputItem
	byID       map[string]*outputItem
	anonymous  *outputItem
	open       *outputItem
	held       []string
	calls      []toolCall
	appended   []json.RawMessage
	remembered *backendFailure
	usage      *backendUsage
	output     []json.RawMessage
	outBytes   int
	removed    map[string]int
}

func newResponseStream(sink streamSink, account, model string) *responseStream {
	return &responseStream{sink: sink, account: account, model: model, items: map[int]*outputItem{}, byID: map[string]*outputItem{}}
}

func (s *responseStream) item(ev backendEvent, id, kind string) *outputItem {
	var it *outputItem
	if s.anonymous != nil && (s.anonymous.done || s.anonymous.identified) {
		s.anonymous = nil
	}
	if ev.OutputIndex != nil {
		it = s.items[*ev.OutputIndex]
	}
	if it == nil && id != "" {
		it = s.byID[id]
	}
	identified := ev.OutputIndex != nil || id != ""
	if it == nil && !identified && s.open != nil && s.open.kind == kind {
		it = s.open
	}
	if it == nil && s.anonymous != nil && (!identified || s.anonymous.kind == kind) {
		it = s.anonymous
	}
	if it == nil {
		it = &outputItem{kind: kind, sent: map[int]bool{}}
	}
	if identified {
		it.identified = true
		if s.anonymous == it {
			s.anonymous = nil
		}
		if ev.OutputIndex != nil && s.items[*ev.OutputIndex] == nil {
			s.items[*ev.OutputIndex] = it
		}
		if id != "" && s.byID[id] == nil {
			s.byID[id] = it
		}
	} else if !it.done && !it.identified {
		s.anonymous = it
	}
	if it.kind == "" {
		it.kind = kind
	}
	if it.id == "" {
		it.id = id
	}
	return it
}

func (s *responseStream) waits(it *outputItem) bool {
	return s.open != nil && it != s.open && !it.done && (it.kind == "reasoning" || it.kind == "message")
}

func (s *responseStream) openBlock(it *outputItem, kind string) error {
	if err := s.closeBlock(); err != nil {
		return err
	}
	it.opened, s.open = true, it
	return s.sink.open(kind)
}

func (s *responseStream) closeBlock() error {
	it := s.open
	if it == nil {
		return nil
	}
	it.opened, s.open = false, nil
	if !it.done {
		it.done = true
		switch {
		case it.kind == "message" && it.streamed.Len() > 0:
			s.appended = append(s.appended, inputItem(assistantTextItem(it.streamed.String(), phaseCommentary)))
		case it.kind == "reasoning":
			sig := keepaliveSignature
			if item, ok := s.completedReasoning(it.id); ok {
				sig = carrierSignature(s.account, s.model, item)
				s.appended = append(s.appended, inputItem(item))
			}
			if err := s.sink.signature(sig); err != nil {
				return err
			}
		}
	}
	return s.sink.close()
}

func (s *responseStream) completedReasoning(id string) (json.RawMessage, bool) {
	if id == "" {
		return nil, false
	}
	for _, raw := range s.output {
		item, ok := decodeItem(raw)
		fields, _ := exactObject(raw)
		if encrypted, _ := fields.text("encrypted_content"); ok && item.Type == "reasoning" && item.ID == id && encrypted != "" {
			return raw, true
		}
	}
	return nil, false
}

func (s *responseStream) finishBlock() error {
	if err := s.closeBlock(); err != nil {
		return err
	}
	held := s.held
	s.held = nil
	for _, data := range held {
		if _, err := s.handle(data); err != nil {
			return err
		}
	}
	return nil
}

func (s *responseStream) delta(kind, text string) error {
	s.outBytes += len(text)
	return s.sink.delta(kind, text)
}

func summaryText(index int, text string) string {
	if index > 0 {
		return "\n\n" + text
	}
	return text
}

func (s *responseStream) hold(data string, it *outputItem) bool {
	if !s.waits(it) {
		return false
	}
	s.held = append(s.held, data)
	return true
}

func (s *responseStream) handle(data string) (streamState, error) {
	members, err := parseJSONObject([]byte(data))
	if err != nil {
		return streaming, nil
	}
	if kind, terminal := terminalKind(members); terminal {
		return s.terminal(kind, members)
	}
	ev, ok := decodeEvent(members)
	if !ok {
		return streaming, nil
	}
	switch ev.Type {
	case "response.output_item.added":
		item, _ := decodeItem(ev.Item)
		it := s.item(ev, item.ID, item.Type)
		if s.hold(data, it) {
			return streaming, nil
		}
		switch item.Type {
		case "reasoning", "message":
			if it.opened || it.done {
				return streaming, nil
			}
			kind := "thinking"
			if item.Type == "message" {
				kind = "text"
			}
			return streaming, s.openBlock(it, kind)
		}
	case "response.reasoning_summary_text.done":
		it := s.byID[ev.ItemID]
		if it == nil || it.kind != "reasoning" || it.sent[ev.SummaryIndex] {
			return streaming, nil
		}
		if s.hold(data, it) || it != s.open {
			return streaming, nil
		}
		it.sent[ev.SummaryIndex] = true
		return streaming, s.delta("thinking", summaryText(ev.SummaryIndex, ev.Text))
	case "response.output_text.delta":
		it := s.item(ev, ev.ItemID, "message")
		if it.kind != "message" || it.done || s.hold(data, it) {
			return streaming, nil
		}
		if !it.opened {
			if err := s.openBlock(it, "text"); err != nil {
				return streaming, err
			}
		}
		it.streamed.WriteString(ev.Delta)
		return streaming, s.delta("text", ev.Delta)
	case "response.output_item.done":
		return streaming, s.itemDone(ev, data)
	}
	return streaming, nil
}

var responseCritical = []string{"status", "incomplete_details", "error"}

func (s *responseStream) terminal(kind string, members jsonObject) (streamState, error) {
	fields, ok := uniqueFields(members, "type", "response", "error")
	switch {
	case kind == "response.completed" && (!ok || fields.holds("error")):
		return streaming, errBadCompletion
	case !ok:
		return streaming, errBadTerminal
	case kind == "response.completed":
		return s.completed(fields["response"])
	case kind == "error":
		raw := fields["error"]
		if _, object := exactObject(raw); fields.holds("error") && !object {
			return streaming, errBadTerminal
		}
		failure := readWireError(fromEvent, raw)
		if failure.has(terminalEventCodes...) != "" {
			return streaming, failure
		}
		s.remembered = failure
		return streaming, nil
	}
	response, ok := uniqueObject(fields["response"], responseCritical...)
	if !ok {
		return streaming, errBadTerminal
	}
	if kind == "response.failed" {
		return streaming, readWireError(fromFailed, response["error"])
	}
	details, _ := exactObject(response["incomplete_details"])
	switch reason, _ := details.text("reason"); reason {
	case "interrupted":
		return streaming, errInterrupted
	case "content_filter":
		return streaming, declined(reason)
	case "":
		return streaming, unusable("incomplete")
	default:
		if !slices.Contains(knownIncomplete, reason) {
			reason = "incomplete"
		}
		return streaming, unusable(reason)
	}
}

var knownIncomplete = []string{"max_output_tokens"}

func (s *responseStream) itemDone(ev backendEvent, data string) error {
	item, ok := decodeItem(ev.Item)
	if !ok {
		return errUnreadableItem
	}
	it := s.item(ev, item.ID, item.Type)
	if it.done || s.hold(data, it) {
		return nil
	}
	switch item.Type {
	case "reasoning":
		if !it.opened {
			if err := s.openBlock(it, "thinking"); err != nil {
				return err
			}
		}
		for i, part := range item.Summary {
			if !it.sent[i] {
				it.sent[i] = true
				if err := s.delta("thinking", summaryText(i, part.Text)); err != nil {
					return err
				}
			}
		}
		if err := s.sink.signature(carrierSignature(s.account, s.model, ev.Item)); err != nil {
			return err
		}
		it.done = true
		s.appended = append(s.appended, inputItem(ev.Item))
		return s.finishBlock()
	case "message":
		var final strings.Builder
		for _, part := range item.Content {
			switch part.Type {
			case "refusal":
				return declined("refusal")
			case "output_text":
				final.WriteString(part.Text)
			}
		}
		if !it.opened {
			if final.Len() == 0 {
				it.done = true
				return nil
			}
			if err := s.openBlock(it, "text"); err != nil {
				return err
			}
		}
		rest, ok := strings.CutPrefix(final.String(), it.streamed.String())
		if !ok {
			return errContradiction
		}
		if rest != "" {
			it.streamed.WriteString(rest)
			if err := s.delta("text", rest); err != nil {
				return err
			}
		}
		it.done = true
		if final.Len() > 0 {
			s.appended = append(s.appended, inputItem(assistantTextItem(final.String(), phaseCommentary)))
		}
		return s.finishBlock()
	case "function_call":
		it.done = true
		args := strings.TrimSpace(item.Arguments)
		if args == "" {
			args = "{}"
		}
		var object map[string]json.RawMessage
		if json.Unmarshal([]byte(args), &object) != nil || object == nil {
			return errToolArguments
		}
		if slices.ContainsFunc(s.calls, func(c toolCall) bool { return c.id == item.CallID }) {
			return nil
		}
		s.calls = append(s.calls, toolCall{id: item.CallID, name: item.Name, input: json.RawMessage(args)})
	}
	return nil
}

func (s *responseStream) completed(raw json.RawMessage) (streamState, error) {
	var response struct {
		Status          string
		Usage           *backendUsage
		EndTurn         *bool
		Transformations []struct {
			Type   string `json:"type"`
			Action string `json:"action"`
			Reason string `json:"reason"`
		}
	}
	fields, ok := uniqueObject(raw, responseCritical...)
	if !ok || !fields.decode("status", &response.Status) || !fields.decode("usage", &response.Usage) ||
		!fields.decode("end_turn", &response.EndTurn) || !fields.decode("input_transformations", &response.Transformations) ||
		fields.holds("incomplete_details") || fields.holds("error") {
		return streaming, errBadCompletion
	}
	if _, present := fields["status"]; present && response.Status != "completed" {
		return streaming, errBadCompletion
	}
	s.usage = response.Usage
	if json.Unmarshal(fields["output"], &s.output) != nil {
		s.output = nil
	}
	for _, t := range response.Transformations {
		if t.Type == "reasoning" && t.Action == "removed" {
			reason := t.Reason
			if !slices.Contains(removalReasons, reason) {
				reason = "other"
			}
			if s.removed == nil {
				s.removed = map[string]int{}
			}
			s.removed[reason]++
		}
	}
	for s.open != nil || len(s.held) > 0 {
		if err := s.finishBlock(); err != nil {
			return streaming, err
		}
	}
	if len(s.calls) == 0 && response.EndTurn != nil && !*response.EndTurn {
		return continuing, nil
	}
	for _, call := range s.calls {
		s.outBytes += len(call.input)
		if err := s.sink.tool(call.id, call.name, call.input); err != nil {
			return streaming, err
		}
	}
	return completed, nil
}

var removalReasons = []string{"organization_mismatch", "end_user_mismatch", "model_mismatch", "prefix_mismatch", "turn_boundary"}

func (s *responseStream) ended(err error) error {
	if s.remembered != nil {
		return s.remembered
	}
	return err
}
