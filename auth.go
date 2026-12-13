package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	codexTokenURL       = "https://auth.openai.com/oauth/token"
	codexIssuer         = "https://auth.openai.com"
	codexClientID       = "app_EMoamEEZ73f0CkXaXp7hrann"
	refreshWindow       = 60 * time.Second
	refreshInterval     = 8 * 24 * time.Hour
	refreshTimeout      = 45 * time.Second
	reusedPollInterval  = 250 * time.Millisecond
	reusedPollDuration  = 5 * time.Second
	maxTokenResponse    = 1 << 20
	reasonProactive     = "proactive_expiry"
	reasonScheduled     = "scheduled"
	reasonUnauthorized  = "unauthorized_recovery"
	codeRefreshReused   = "refresh_token_reused"
	codeRefreshExpired  = "refresh_token_expired"
	codeRefreshRevoked  = "refresh_token_invalidated"
	codeInvalidGrant    = "invalid_grant"
	maxAuthSymlinkDepth = 40
	lockRetryInterval   = 10 * time.Millisecond
)

var (
	errNotSignedIn        = &APIError{400, "invalid_request_error", "Codex is not signed in with a ChatGPT account. Run `codex login`."}
	errLoginExpired       = &APIError{400, "invalid_request_error", "ChatGPT login expired. Run `codex login`, then retry."}
	errAccountChanged     = &APIError{400, "invalid_request_error", "ChatGPT account changed during the request. Retry."}
	errAuthFileUnsafe     = &APIError{400, "invalid_request_error", "auth.json cannot be updated safely."}
	errRefreshedElsewhere = &APIError{529, "overloaded_error", "ChatGPT login is being refreshed elsewhere."}
	errAuthUnreadable     = &APIError{500, "api_error", "cannot read auth.json"}
	syncFile              = (*os.File).Sync
	jwtPattern            = regexp.MustCompile(`eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*`)
	knownRefreshCodes     = map[string]bool{
		codeRefreshReused: true, codeRefreshExpired: true, codeRefreshRevoked: true, codeInvalidGrant: true,
		"invalid_request": true, "invalid_client": true, "unauthorized_client": true, "unsupported_grant_type": true,
		"invalid_scope": true, "access_denied": true, "server_error": true, "temporarily_unavailable": true,
	}
)

func refreshUnavailable(reason string) *APIError {
	return &APIError{500, "api_error", "ChatGPT login refresh failed (" + reason + ")."}
}

type Identity struct {
	AccountID  string
	UserID     string
	LoginOwner string
}

func (i Identity) Hash() string {
	data, _ := json.Marshal([]string{i.AccountID, i.UserID, i.LoginOwner})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:16]
}

type Credentials struct {
	AccessToken string
	AccountID   string
	Fedramp     bool
	Identity    Identity
}

type AuthStore struct {
	ctx      context.Context
	home     string
	client   *http.Client
	tokenURL string
	logger   *log.Logger
	now      func() time.Time

	mu      sync.Mutex
	state   *authState
	pending *pendingTokens
	flights map[Identity]*refreshFlight
	reused  map[string]bool
}

type authState struct {
	doc         jsonObject
	tokens      jsonObject
	access      string
	refresh     string
	idToken     string
	identity    Identity
	fedramp     bool
	lastRefresh time.Time
	stamp       fileStamp
}

type fileStamp struct {
	mtime int64
	size  int64
	inode uint64
}

type pendingTokens struct {
	identity    Identity
	baseAccess  string
	baseRefresh string
	idToken     string
	access      string
	refresh     string
	at          time.Time
}

type refreshFlight struct {
	failed string
	done   chan struct{}
	creds  Credentials
	err    error
}

func NewAuthStore(ctx context.Context, home string, client *http.Client, tokenURL string) *AuthStore {
	return &AuthStore{
		ctx: ctx, home: home, client: client, tokenURL: tokenURL, logger: log.Default(), now: time.Now,
		flights: map[Identity]*refreshFlight{}, reused: map[string]bool{},
	}
}

func DefaultAuthStore(ctx context.Context) *AuthStore {
	return NewAuthStore(ctx, codexHome(), gatewayHTTPClient(), tokenEndpoint())
}

func codexHome() string {
	if home := os.Getenv("CODEX_HOME"); home != "" {
		return home
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".codex")
}

func tokenEndpoint() string {
	if os.Getenv("ASTRA_LIVECHECK") == "1" && os.Getenv("ASTRA_TOKEN_URL") != "" {
		return os.Getenv("ASTRA_TOKEN_URL")
	}
	return codexTokenURL
}

func gatewayHTTPClient() *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = dialer.DialContext
	transport.TLSHandshakeTimeout = 10 * time.Second
	return &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (s *AuthStore) authPath() string { return s.home + string(os.PathSeparator) + "auth.json" }

func (s *AuthStore) lockPath() string { return s.home + string(os.PathSeparator) + "auth.lock" }

func (s *AuthStore) Pin() (Identity, error) {
	st, err := s.load(false)
	if err != nil {
		return Identity{}, err
	}
	return st.identity, nil
}

func (s *AuthStore) Holds(pin Identity) error {
	current, err := s.Pin()
	if err != nil {
		return err
	}
	if current != pin {
		return errAccountChanged
	}
	return nil
}

func (s *AuthStore) Credentials(ctx context.Context, pin Identity) (Credentials, error) {
	st, err := s.load(false)
	if err != nil {
		return Credentials{}, err
	}
	if st.identity != pin {
		return Credentials{}, errAccountChanged
	}
	if !s.hasPending(pin) && s.expiring(st) == "" {
		return st.credentials(), nil
	}
	return s.refresh(ctx, pin, "")
}

func (s *AuthStore) Unauthorized(ctx context.Context, pin Identity, failed string) (Credentials, error) {
	return s.refresh(ctx, pin, failed)
}

func (s *AuthStore) Send(ctx context.Context, pin Identity, send func(Credentials) (*http.Response, error)) (*http.Response, error) {
	creds, err := s.Credentials(ctx, pin)
	if err != nil {
		return nil, err
	}
	resp, err := send(creds)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	discard(resp)
	if creds, err = s.Unauthorized(ctx, pin, creds.AccessToken); err != nil {
		return nil, err
	}
	resp, err = send(creds)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	discard(resp)
	return nil, errLoginExpired
}

func discard(resp *http.Response) {
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxTokenResponse))
	resp.Body.Close()
}

func (s *AuthStore) Redact(text string) string {
	s.mu.Lock()
	var secrets []string
	if s.state != nil {
		secrets = append(secrets, s.state.access, s.state.refresh, s.state.idToken)
	}
	if p := s.pending; p != nil {
		secrets = append(secrets, p.access, p.refresh, p.idToken)
	}
	s.mu.Unlock()
	for _, secret := range secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[redacted]")
		}
	}
	return jwtPattern.ReplaceAllString(text, "[redacted]")
}

func (s *AuthStore) logf(format string, args ...any) {
	s.logger.Print(s.Redact(fmt.Sprintf("auth: "+format, args...)))
}

func (st *authState) credentials() Credentials {
	return Credentials{AccessToken: st.access, AccountID: st.identity.AccountID, Fedramp: st.fedramp, Identity: st.identity}
}

func accessExpiry(access string) (time.Time, bool) {
	var claims struct {
		Exp *float64 `json:"exp"`
	}
	if !decodeJWT(access, &claims) || claims.Exp == nil {
		return time.Time{}, false
	}
	return time.Unix(int64(*claims.Exp), 0), true
}

func (s *AuthStore) expired(st *authState) bool {
	exp, ok := accessExpiry(st.access)
	return ok && !s.now().Before(exp)
}

func (s *AuthStore) expiring(st *authState) string {
	now := s.now()
	if exp, ok := accessExpiry(st.access); ok {
		if !now.Add(refreshWindow).Before(exp) {
			return reasonProactive
		}
		return ""
	}
	if !st.lastRefresh.IsZero() && now.Sub(st.lastRefresh) >= refreshInterval {
		return reasonScheduled
	}
	return ""
}

func (s *AuthStore) load(force bool) (*authState, error) {
	info, err := os.Stat(s.authPath())
	if err != nil {
		return nil, readFailure(err)
	}
	stamp := stampOf(info)
	s.mu.Lock()
	cached := s.state
	s.mu.Unlock()
	if !force && cached != nil && cached.stamp == stamp {
		return cached, nil
	}
	st, err := s.read()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.state = st
	s.mu.Unlock()
	return st, nil
}

func (s *AuthStore) read() (*authState, error) {
	file, err := os.Open(s.authPath())
	if err != nil {
		return nil, readFailure(err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, readFailure(err)
	}
	data, err := io.ReadAll(file)
	if err != nil {
		return nil, readFailure(err)
	}
	st, err := parseAuth(data)
	if err != nil {
		return nil, err
	}
	st.stamp = stampOf(info)
	return st, nil
}

func readFailure(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return errNotSignedIn
	}
	return errAuthUnreadable
}

func stampOf(info os.FileInfo) fileStamp {
	stamp := fileStamp{mtime: info.ModTime().UnixNano(), size: info.Size()}
	if sys, ok := info.Sys().(*syscall.Stat_t); ok {
		stamp.inode = sys.Ino
	}
	return stamp
}

func parseAuth(data []byte) (*authState, error) {
	doc, err := parseJSONObject(data)
	if err != nil || resolvedAuthMode(doc) != "chatgpt" {
		return nil, errNotSignedIn
	}
	raw, ok := doc.get("tokens")
	if !ok {
		return nil, errNotSignedIn
	}
	tokens, err := parseJSONObject(raw)
	if err != nil {
		return nil, errNotSignedIn
	}
	st := &authState{doc: doc, tokens: tokens, access: tokens.text("access_token"), refresh: tokens.text("refresh_token"), idToken: tokens.text("id_token")}
	if strings.TrimSpace(st.access) == "" || strings.TrimSpace(st.refresh) == "" {
		return nil, errNotSignedIn
	}
	if raw, ok := tokens.get("oauth_provenance"); ok && string(raw) != "null" {
		var provenance struct {
			Issuer   string `json:"issuer"`
			ClientID string `json:"client_id"`
		}
		if json.Unmarshal(raw, &provenance) != nil || strings.TrimRight(provenance.Issuer, "/") != codexIssuer || provenance.ClientID != codexClientID {
			return nil, errNotSignedIn
		}
	}
	st.identify()
	if strings.TrimSpace(st.identity.AccountID) == "" {
		return nil, errNotSignedIn
	}
	if last, err := time.Parse(time.RFC3339Nano, doc.text("last_refresh")); err == nil {
		st.lastRefresh = last
	}
	return st, nil
}

func (st *authState) identify() {
	var claims idClaims
	decodeJWT(st.idToken, &claims)
	st.identity = Identity{AccountID: st.tokens.text("account_id"), UserID: claims.Auth.ChatGPTUserID, LoginOwner: st.tokens.text("login_owner_id")}
	if st.identity.AccountID == "" {
		st.identity.AccountID = claims.Auth.AccountID
	}
	if st.identity.UserID == "" {
		st.identity.UserID = claims.Auth.UserID
	}
	st.fedramp = claims.Auth.Fedramp
}

func resolvedAuthMode(doc jsonObject) string {
	if doc.present("auth_mode") {
		return doc.text("auth_mode")
	}
	for _, key := range []string{"personal_access_token", "bedrock_api_key", "bedrock_access_keys", "OPENAI_API_KEY"} {
		if doc.present(key) {
			return key
		}
	}
	return "chatgpt"
}

type idClaims struct {
	Auth struct {
		AccountID     string `json:"chatgpt_account_id"`
		ChatGPTUserID string `json:"chatgpt_user_id"`
		UserID        string `json:"user_id"`
		Fedramp       bool   `json:"chatgpt_account_is_fedramp"`
	} `json:"https://api.openai.com/auth"`
}

func decodeJWT(token string, target any) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return false
	}
	return json.Unmarshal(payload, target) == nil
}

func (s *AuthStore) hasPending(pin Identity) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pending != nil && s.pending.identity == pin
}

func (p *pendingTokens) basedOn(st *authState) bool {
	return p.identity == st.identity && p.baseAccess == st.access && p.baseRefresh == st.refresh
}

func (s *AuthStore) refresh(ctx context.Context, pin Identity, failed string) (Credentials, error) {
	for attempt := 0; ; attempt++ {
		flight := s.flight(pin, failed)
		select {
		case <-flight.done:
		case <-ctx.Done():
			return Credentials{}, ctx.Err()
		}
		joinedOther := failed != "" && flight.failed != failed
		if attempt > 0 || !joinedOther || flight.err != nil || flight.creds.AccessToken != failed {
			return flight.creds, flight.err
		}
	}
}

func (s *AuthStore) flight(pin Identity, failed string) *refreshFlight {
	s.mu.Lock()
	defer s.mu.Unlock()
	if flight := s.flights[pin]; flight != nil {
		return flight
	}
	flight := &refreshFlight{failed: failed, done: make(chan struct{})}
	s.flights[pin] = flight
	go func() {
		flight.creds, flight.err = s.runRefresh(pin, failed)
		s.mu.Lock()
		delete(s.flights, pin)
		s.mu.Unlock()
		close(flight.done)
	}()
	return flight
}

func (s *AuthStore) runRefresh(pin Identity, failed string) (Credentials, error) {
	st, err := s.load(true)
	if err != nil {
		return Credentials{}, err
	}
	if st.identity != pin {
		return Credentials{}, errAccountChanged
	}
	view, carried := s.settle(st)
	base := st
	if carried == nil {
		base = view
	}
	if view.identity != pin {
		return Credentials{}, errAccountChanged
	}
	reason := s.expiring(view)
	if failed != "" && view.access == failed {
		reason = reasonUnauthorized
	}
	if reason == "" {
		return view.credentials(), nil
	}
	if !s.replaceable() {
		return Credentials{}, errAuthFileUnsafe
	}
	response, failure := s.requestRefresh(view.refresh, reason)
	if failure != nil {
		return s.recover(pin, view.refresh, base.refresh, failure)
	}
	next, _ := s.persist(base, carried.rotate(base, response, s.now()))
	if next.identity != pin {
		return Credentials{}, errAccountChanged
	}
	if response.AccessToken == "" && (s.expired(next) || next.access == failed) {
		return Credentials{}, refreshUnavailable("no access token")
	}
	return next.credentials(), nil
}

func (s *AuthStore) settle(st *authState) (*authState, *pendingTokens) {
	s.mu.Lock()
	p := s.pending
	if p != nil && !p.basedOn(st) {
		s.pending, p = nil, nil
	}
	s.mu.Unlock()
	if p == nil {
		return st, nil
	}
	view, kept := s.persist(st, p)
	if !kept {
		return view, nil
	}
	return view, p
}

func (p *pendingTokens) rotate(file *authState, response tokenResponse, at time.Time) *pendingTokens {
	next := &pendingTokens{
		identity: file.identity, baseAccess: file.access, baseRefresh: file.refresh,
		idToken: response.IDToken, access: response.AccessToken, refresh: response.RefreshToken, at: at,
	}
	if p != nil {
		next.idToken = firstNonEmpty(next.idToken, p.idToken)
		next.access = firstNonEmpty(next.access, p.access)
		next.refresh = firstNonEmpty(next.refresh, p.refresh)
	}
	return next
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

type tokenResponse struct {
	IDToken      string `json:"id_token"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

type refreshFailure struct {
	status int
	code   string
	err    *APIError
}

func (s *AuthStore) requestRefresh(refreshToken, reason string) (tokenResponse, *refreshFailure) {
	body, _ := json.Marshal(struct {
		GrantType     string `json:"grant_type"`
		ClientID      string `json:"client_id"`
		RefreshToken  string `json:"refresh_token"`
		RefreshReason string `json:"refresh_reason"`
	}{"refresh_token", codexClientID, refreshToken, reason})
	ctx, cancel := context.WithTimeout(s.ctx, refreshTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.tokenURL, bytes.NewReader(body))
	if err != nil {
		return tokenResponse{}, &refreshFailure{err: refreshUnavailable("no request")}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		s.logf("refresh failed: no response")
		return tokenResponse{}, &refreshFailure{err: refreshUnavailable("no response")}
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenResponse))
	if err != nil {
		s.logf("refresh failed: response cut")
		return tokenResponse{}, &refreshFailure{err: refreshUnavailable("response cut")}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		code := strings.ToLower(refreshErrorCode(payload))
		shown := "unknown"
		if knownRefreshCodes[code] {
			shown = code
		}
		reduced := "http " + strconv.Itoa(resp.StatusCode) + ": " + shown
		s.logf("refresh failed: %s", reduced)
		return tokenResponse{}, &refreshFailure{status: resp.StatusCode, code: code, err: refreshUnavailable(reduced)}
	}
	var answer tokenResponse
	err = json.Unmarshal(payload, &answer)
	for _, field := range []*string{&answer.IDToken, &answer.AccessToken, &answer.RefreshToken} {
		if strings.TrimSpace(*field) == "" {
			*field = ""
		}
	}
	if err != nil || (answer.IDToken == "" && answer.AccessToken == "" && answer.RefreshToken == "") || (answer.IDToken != "" && !decodeJWT(answer.IDToken, &map[string]any{})) {
		s.logf("refresh failed: unusable token response")
		return tokenResponse{}, &refreshFailure{err: refreshUnavailable("unusable token response")}
	}
	return answer, nil
}

func refreshErrorCode(payload []byte) string {
	var body struct {
		Error json.RawMessage `json:"error"`
		Code  json.RawMessage `json:"code"`
	}
	if json.Unmarshal(payload, &body) != nil {
		return ""
	}
	var text string
	if json.Unmarshal(body.Error, &text) == nil && strings.TrimSpace(text) != "" {
		return text
	}
	var nested struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(body.Error, &nested) == nil && strings.TrimSpace(nested.Code) != "" {
		return nested.Code
	}
	if json.Unmarshal(body.Code, &text) == nil {
		return text
	}
	return ""
}

func (s *AuthStore) recover(pin Identity, sent, fileRefresh string, failure *refreshFailure) (Credentials, error) {
	reused := failure.code == codeRefreshReused
	rejected := failure.status == http.StatusUnauthorized || failure.code == codeRefreshExpired || failure.code == codeRefreshRevoked ||
		(failure.status == http.StatusBadRequest && failure.code == codeInvalidGrant)
	if !reused && !rejected {
		return Credentials{}, failure.err
	}
	if creds, ok, err := s.lockedReread(pin, fileRefresh); ok || err != nil {
		return creds, err
	}
	s.mu.Lock()
	again := s.reused[sent]
	s.mu.Unlock()
	if !reused || again {
		return Credentials{}, errLoginExpired
	}
	deadline := s.now().Add(reusedPollDuration)
	for s.now().Before(deadline) {
		select {
		case <-s.ctx.Done():
			return Credentials{}, refreshUnavailable("shutting down")
		case <-time.After(reusedPollInterval):
		}
		st, err := s.load(true)
		if err != nil {
			return Credentials{}, err
		}
		if st.identity != pin {
			return Credentials{}, errAccountChanged
		}
		if st.refresh != fileRefresh {
			s.dropPending()
			return st.credentials(), nil
		}
	}
	s.mu.Lock()
	s.reused[sent] = true
	s.mu.Unlock()
	return Credentials{}, errRefreshedElsewhere
}

func (s *AuthStore) lockedReread(pin Identity, fileRefresh string) (Credentials, bool, error) {
	lock, err := s.lock()
	if err != nil {
		return Credentials{}, false, refreshUnavailable("auth.lock unavailable")
	}
	st, err := s.load(true)
	unlock(lock)
	if err != nil {
		return Credentials{}, false, err
	}
	if st.identity != pin {
		return Credentials{}, false, errAccountChanged
	}
	if st.refresh == fileRefresh {
		return Credentials{}, false, nil
	}
	s.dropPending()
	return st.credentials(), true, nil
}

func (s *AuthStore) dropPending() {
	s.mu.Lock()
	s.pending = nil
	s.mu.Unlock()
}

func (s *AuthStore) persist(base *authState, p *pendingTokens) (*authState, bool) {
	st, err := s.persistLocked(p)
	if err == nil {
		return st, false
	}
	s.logf("persist failed, keeping rotated tokens in memory: %v", err)
	s.mu.Lock()
	s.pending = p
	s.mu.Unlock()
	return base.with(p), true
}

func (s *AuthStore) persistLocked(p *pendingTokens) (*authState, error) {
	lock, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer unlock(lock)
	st, err := s.load(true)
	if err != nil {
		return nil, err
	}
	if !p.basedOn(st) {
		s.dropPending()
		return st, nil
	}
	if !s.replaceable() {
		return nil, errAuthFileUnsafe
	}
	tokens := st.tokens
	if p.idToken != "" {
		tokens = tokens.set("id_token", jsonString(p.idToken))
	}
	if p.access != "" {
		tokens = tokens.set("access_token", jsonString(p.access))
	}
	if p.refresh != "" {
		tokens = tokens.set("refresh_token", jsonString(p.refresh))
	}
	doc := st.doc.set("tokens", tokens.compact()).set("last_refresh", jsonString(p.at.UTC().Format(time.RFC3339Nano)))
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, doc.compact(), "", "  "); err != nil {
		return nil, err
	}
	if err := replaceFile(s.authPath(), pretty.Bytes()); err != nil {
		return nil, err
	}
	s.dropPending()
	return s.load(true)
}

func (st *authState) with(p *pendingTokens) *authState {
	next := *st
	if p.access != "" {
		next.access = p.access
	}
	if p.refresh != "" {
		next.refresh = p.refresh
	}
	if p.idToken != "" {
		next.idToken = p.idToken
		next.identify()
	}
	next.lastRefresh = p.at
	return &next
}

func (s *AuthStore) lock() (*os.File, error) {
	file, err := os.OpenFile(s.lockPath(), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return file, nil
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EINTR {
			file.Close()
			return nil, err
		}
		select {
		case <-s.ctx.Done():
			file.Close()
			return nil, s.ctx.Err()
		case <-time.After(lockRetryInterval):
		}
	}
}

func unlock(file *os.File) {
	_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	file.Close()
}

func resolveAuthFile(path string) (string, error) {
	for range maxAuthSymlinkDepth {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return path, nil
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return path, nil
		}
		target, err := os.Readlink(path)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(target) {
			target = parentDir(path) + string(os.PathSeparator) + target
		}
		path = target
	}
	return "", errors.New("too many auth.json symlinks")
}

func parentDir(path string) string {
	i := strings.LastIndexByte(path, os.PathSeparator)
	switch {
	case i < 0:
		return "."
	case i == 0:
		return string(os.PathSeparator)
	}
	return path[:i]
}

func (s *AuthStore) replaceable() bool {
	target, err := resolveAuthFile(s.authPath())
	if err != nil {
		return false
	}
	info, err := os.Stat(target)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o222 == 0 {
		return false
	}
	if sys, ok := info.Sys().(*syscall.Stat_t); ok && sys.Nlink > 1 {
		return false
	}
	file, err := os.OpenFile(target, os.O_WRONLY, 0)
	if err != nil {
		return false
	}
	file.Close()
	return true
}

func replaceFile(path string, data []byte) error {
	target, err := resolveAuthFile(path)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(parentDir(target), ".auth-")
	if err != nil {
		return err
	}
	written := false
	defer func() {
		if !written {
			os.Remove(tmp.Name())
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := syncFile(tmp); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), target); err != nil {
		return err
	}
	written = true
	return nil
}

type jsonMember struct {
	Key   string
	Value json.RawMessage
}

type jsonObject []jsonMember

func parseJSONObject(data []byte) (jsonObject, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, errors.New("not a JSON object")
	}
	var obj jsonObject
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		obj = append(obj, jsonMember{Key: tok.(string), Value: value})
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing data after JSON object")
	}
	return obj, nil
}

func (o jsonObject) get(key string) (json.RawMessage, bool) {
	for _, m := range o {
		if m.Key == key {
			return m.Value, true
		}
	}
	return nil, false
}

func (o jsonObject) present(key string) bool {
	raw, ok := o.get(key)
	return ok && string(raw) != "null"
}

func (o jsonObject) text(key string) string {
	raw, _ := o.get(key)
	var text string
	_ = json.Unmarshal(raw, &text)
	return text
}

func (o jsonObject) set(key string, value json.RawMessage) jsonObject {
	next := append(jsonObject(nil), o...)
	for i := range next {
		if next[i].Key == key {
			next[i].Value = value
			return next
		}
	}
	return append(next, jsonMember{Key: key, Value: value})
}

func (o jsonObject) compact() json.RawMessage {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, m := range o {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.Write(jsonString(m.Key))
		buf.WriteByte(':')
		_ = json.Compact(&buf, m.Value)
	}
	buf.WriteByte('}')
	return buf.Bytes()
}

func jsonString(text string) json.RawMessage {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(text)
	return bytes.TrimRight(buf.Bytes(), "\n")
}
