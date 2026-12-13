package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func randomHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func testJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc.EncodeToString(payload) + "." + enc.EncodeToString([]byte(randomHex(t, 16)))
}

func accessToken(t *testing.T, exp time.Time) string {
	return testJWT(t, map[string]any{"exp": exp.Unix(), "jti": randomHex(t, 8)})
}

type testLogin struct {
	AccountID   string
	UserID      string
	LoginOwner  string
	Fedramp     bool
	Access      string
	Refresh     string
	ID          string
	LastRefresh string
	Provenance  string
}

func newTestLogin(t *testing.T) testLogin {
	l := testLogin{
		AccountID:   "acct-" + randomHex(t, 6),
		UserID:      "user-" + randomHex(t, 6),
		Access:      accessToken(t, time.Now().Add(time.Hour)),
		Refresh:     "rt_" + randomHex(t, 24),
		LastRefresh: time.Now().UTC().Format(time.RFC3339Nano),
	}
	l.ID = l.idToken(t)
	return l
}

func (l testLogin) idToken(t *testing.T) string {
	return testJWT(t, map[string]any{
		"email": "someone@example.invalid",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id":         l.AccountID,
			"chatgpt_user_id":            l.UserID,
			"chatgpt_account_is_fedramp": l.Fedramp,
		},
	})
}

func (l testLogin) document() string {
	tokens := fmt.Sprintf(`"id_token":%q,"access_token":%q,"refresh_token":%q,"account_id":%q`, l.ID, l.Access, l.Refresh, l.AccountID)
	if l.LoginOwner != "" {
		tokens += fmt.Sprintf(`,"login_owner_id":%q`, l.LoginOwner)
	}
	if l.Provenance != "" {
		tokens += `,"oauth_provenance":` + l.Provenance
	}
	doc := fmt.Sprintf(`{"auth_mode":"chatgpt","OPENAI_API_KEY":null,"tokens":{%s}`, tokens)
	if l.LastRefresh != "" {
		doc += fmt.Sprintf(`,"last_refresh":%q`, l.LastRefresh)
	}
	var out bytes.Buffer
	if err := json.Indent(&out, []byte(doc+"}"), "", "  "); err != nil {
		panic(err)
	}
	return out.String()
}

func writeAuthFile(t *testing.T, path, content string) {
	t.Helper()
	tmp := path + ".test-tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

type tokenRequest struct {
	Body    map[string]string
	Header  http.Header
	Content string
}

type tokenServer struct {
	*httptest.Server
	mu       sync.Mutex
	requests []tokenRequest
	respond  func(w http.ResponseWriter, req tokenRequest)
}

func newTokenServer(t *testing.T, respond func(w http.ResponseWriter, req tokenRequest)) *tokenServer {
	s := &tokenServer{respond: respond}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		req := tokenRequest{Header: r.Header.Clone(), Content: string(data)}
		_ = json.Unmarshal(data, &req.Body)
		s.mu.Lock()
		s.requests = append(s.requests, req)
		s.mu.Unlock()
		s.respond(w, req)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *tokenServer) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests)
}

func (s *tokenServer) last() tokenRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests[len(s.requests)-1]
}

func issue(t *testing.T, fields map[string]string) func(http.ResponseWriter, tokenRequest) {
	return func(w http.ResponseWriter, _ tokenRequest) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(fields)
	}
}

func failWith(status int, body string) func(http.ResponseWriter, tokenRequest) {
	return func(w http.ResponseWriter, _ tokenRequest) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

type authFixture struct {
	home  string
	path  string
	store *AuthStore
	logs  *lockedBuffer
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newAuthFixture(t *testing.T, content string, tokenURL string) *authFixture {
	t.Helper()
	home := t.TempDir()
	f := &authFixture{home: home, path: filepath.Join(home, "auth.json"), logs: &lockedBuffer{}}
	if content != "" {
		writeAuthFile(t, f.path, content)
	}
	f.store = NewAuthStore(context.Background(), home, gatewayHTTPClient(), tokenURL)
	f.store.logger = log.New(f.logs, "", 0)
	return f
}

func (f *authFixture) credentials(t *testing.T) (Credentials, error) {
	t.Helper()
	pin, err := f.store.Pin()
	if err != nil {
		return Credentials{}, err
	}
	return f.store.Credentials(context.Background(), pin)
}

func expiringLogin(t *testing.T) testLogin {
	l := newTestLogin(t)
	l.Access = accessToken(t, time.Now().Add(30*time.Second))
	return l
}

func rotated(t *testing.T) map[string]string {
	return map[string]string{"access_token": accessToken(t, time.Now().Add(time.Hour)), "refresh_token": "rt_" + randomHex(t, 24)}
}

func wantAPIError(t *testing.T, err error, status int, kind, message string) {
	t.Helper()
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("error = %v, want APIError", err)
	}
	if apiErr.Status != status || apiErr.Kind != kind || (message != "" && apiErr.Message != message) {
		t.Fatalf("error = %d %s %q, want %d %s %q", apiErr.Status, apiErr.Kind, apiErr.Message, status, kind, message)
	}
}

const (
	notSignedInMessage    = "Codex is not signed in with a ChatGPT account. Run `codex login`."
	loginExpiredMessage   = "ChatGPT login expired. Run `codex login`, then retry."
	accountChangedMessage = "ChatGPT account changed during the request. Retry."
	elsewhereMessage      = "ChatGPT login is being refreshed elsewhere."
	unsafeFileMessage     = "auth.json cannot be updated safely."
)

func noTokenServer(t *testing.T) *tokenServer {
	return newTokenServer(t, func(w http.ResponseWriter, _ tokenRequest) {
		t.Error("unexpected token request")
		w.WriteHeader(500)
	})
}

func TestAuthReadsChatGPTLogin(t *testing.T) {
	l := newTestLogin(t)
	l.Fedramp = true
	l.ID = l.idToken(t)
	f := newAuthFixture(t, l.document(), noTokenServer(t).URL)
	c, err := f.credentials(t)
	if err != nil {
		t.Fatal(err)
	}
	if c.AccessToken != l.Access || c.AccountID != l.AccountID || !c.Fedramp {
		t.Fatalf("credentials: access match %v, account %q, fedramp %v", c.AccessToken == l.Access, c.AccountID, c.Fedramp)
	}
}

func TestAuthIdentityFromLogin(t *testing.T) {
	l := newTestLogin(t)
	l.LoginOwner = "owner-" + randomHex(t, 4)
	f := newAuthFixture(t, l.document(), noTokenServer(t).URL)
	c, err := f.credentials(t)
	if err != nil {
		t.Fatal(err)
	}
	want := Identity{AccountID: l.AccountID, UserID: l.UserID, LoginOwner: l.LoginOwner}
	if c.Identity != want {
		t.Fatalf("identity = %+v, want %+v", c.Identity, want)
	}
}

func TestAuthIdentityHash(t *testing.T) {
	id := Identity{AccountID: "acct-1", UserID: "user-1"}
	if got := id.Hash(); got != "bec923b24e317acf" {
		t.Fatalf("hash = %s", got)
	}
}

func TestAuthAccountIDFromIDTokenClaim(t *testing.T) {
	l := newTestLogin(t)
	doc := strings.Replace(l.document(), fmt.Sprintf(`"account_id": %q`, l.AccountID), `"account_id": null`, 1)
	f := newAuthFixture(t, doc, noTokenServer(t).URL)
	c, err := f.credentials(t)
	if err != nil {
		t.Fatal(err)
	}
	if c.AccountID != l.AccountID {
		t.Fatalf("account id = %q, want %q", c.AccountID, l.AccountID)
	}
}

func TestAuthUserIDFallsBackToUserIDClaim(t *testing.T) {
	l := newTestLogin(t)
	l.ID = testJWT(t, map[string]any{"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": l.AccountID, "user_id": l.UserID}})
	f := newAuthFixture(t, l.document(), noTokenServer(t).URL)
	c, err := f.credentials(t)
	if err != nil {
		t.Fatal(err)
	}
	if c.Identity.UserID != l.UserID {
		t.Fatalf("user id = %q, want %q", c.Identity.UserID, l.UserID)
	}
}

func TestAuthExplicitChatGPTModeIgnoresAPIKey(t *testing.T) {
	l := newTestLogin(t)
	doc := strings.Replace(l.document(), `"OPENAI_API_KEY": null`, `"OPENAI_API_KEY": "sk-test"`, 1)
	f := newAuthFixture(t, doc, noTokenServer(t).URL)
	if _, err := f.credentials(t); err != nil {
		t.Fatal(err)
	}
}

func TestAuthRefusesOtherModes(t *testing.T) {
	l := newTestLogin(t)
	implicit := strings.Replace(l.document(), `"auth_mode": "chatgpt",`, "", 1)
	cases := map[string]string{
		"explicit api key":    strings.Replace(l.document(), `"auth_mode": "chatgpt"`, `"auth_mode": "apikey"`, 1),
		"external tokens":     strings.Replace(l.document(), `"auth_mode": "chatgpt"`, `"auth_mode": "chatgptAuthTokens"`, 1),
		"api key set":         strings.Replace(implicit, `"OPENAI_API_KEY": null`, `"OPENAI_API_KEY": "sk-test"`, 1),
		"personal access":     strings.Replace(implicit, `"OPENAI_API_KEY": null`, `"OPENAI_API_KEY": null, "personal_access_token": "pat"`, 1),
		"bedrock api key":     strings.Replace(implicit, `"OPENAI_API_KEY": null`, `"OPENAI_API_KEY": null, "bedrock_api_key": {"key": "k"}`, 1),
		"bedrock access keys": strings.Replace(implicit, `"OPENAI_API_KEY": null`, `"OPENAI_API_KEY": null, "bedrock_access_keys": {"id": "i"}`, 1),
	}
	for name, doc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newAuthFixture(t, doc, noTokenServer(t).URL)
			_, err := f.credentials(t)
			wantAPIError(t, err, 400, "invalid_request_error", notSignedInMessage)
		})
	}
}

func TestAuthImplicitModeIsChatGPT(t *testing.T) {
	l := newTestLogin(t)
	doc := strings.Replace(l.document(), `"auth_mode": "chatgpt",`, "", 1)
	f := newAuthFixture(t, doc, noTokenServer(t).URL)
	if _, err := f.credentials(t); err != nil {
		t.Fatal(err)
	}
}

func TestAuthRefusesBlankTokens(t *testing.T) {
	l := newTestLogin(t)
	cases := map[string]string{
		"access":  strings.Replace(l.document(), fmt.Sprintf("%q", l.Access), `" "`, 1),
		"refresh": strings.Replace(l.document(), fmt.Sprintf("%q", l.Refresh), `""`, 1),
		"tokens":  fmt.Sprintf(`{"auth_mode": "chatgpt", "OPENAI_API_KEY": null}`),
	}
	for name, doc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newAuthFixture(t, doc, noTokenServer(t).URL)
			_, err := f.credentials(t)
			wantAPIError(t, err, 400, "invalid_request_error", notSignedInMessage)
		})
	}
}

func TestAuthRefusesEmptyAccountID(t *testing.T) {
	l := newTestLogin(t)
	l.ID = testJWT(t, map[string]any{"https://api.openai.com/auth": map[string]any{"chatgpt_user_id": l.UserID}})
	doc := strings.Replace(l.document(), fmt.Sprintf(`"account_id": %q`, l.AccountID), `"account_id": ""`, 1)
	f := newAuthFixture(t, doc, noTokenServer(t).URL)
	_, err := f.credentials(t)
	wantAPIError(t, err, 400, "invalid_request_error", notSignedInMessage)
}

func TestAuthRefusesMissingFile(t *testing.T) {
	f := newAuthFixture(t, "", noTokenServer(t).URL)
	_, err := f.credentials(t)
	wantAPIError(t, err, 400, "invalid_request_error", notSignedInMessage)
}

func TestAuthRefusesOtherProvenance(t *testing.T) {
	cases := map[string]string{
		"issuer":    `{"issuer": "https://auth.example.invalid", "client_id": "app_EMoamEEZ73f0CkXaXp7hrann"}`,
		"client id": `{"issuer": "https://auth.openai.com", "client_id": "app_other"}`,
	}
	for name, provenance := range cases {
		t.Run(name, func(t *testing.T) {
			l := expiringLogin(t)
			l.Provenance = provenance
			server := newTokenServer(t, issue(t, rotated(t)))
			f := newAuthFixture(t, l.document(), server.URL)
			_, err := f.credentials(t)
			wantAPIError(t, err, 400, "invalid_request_error", notSignedInMessage)
			if server.count() != 0 {
				t.Fatalf("token requests = %d", server.count())
			}
		})
	}
}

func TestAuthAcceptsCodexProvenanceWithTrailingSlash(t *testing.T) {
	l := newTestLogin(t)
	l.Provenance = `{"issuer": "https://auth.openai.com/", "client_id": "app_EMoamEEZ73f0CkXaXp7hrann"}`
	f := newAuthFixture(t, l.document(), noTokenServer(t).URL)
	if _, err := f.credentials(t); err != nil {
		t.Fatal(err)
	}
}

func TestAuthKeepsTokenOutsideRefreshWindow(t *testing.T) {
	l := newTestLogin(t)
	l.Access = accessToken(t, time.Now().Add(2*time.Minute))
	f := newAuthFixture(t, l.document(), noTokenServer(t).URL)
	c, err := f.credentials(t)
	if err != nil || c.AccessToken != l.Access {
		t.Fatalf("credentials changed: %v", err)
	}
}

func TestAuthRefreshesInsideExpiryWindow(t *testing.T) {
	l := expiringLogin(t)
	next := rotated(t)
	server := newTokenServer(t, issue(t, next))
	f := newAuthFixture(t, l.document(), server.URL)
	c, err := f.credentials(t)
	if err != nil {
		t.Fatal(err)
	}
	if c.AccessToken != next["access_token"] {
		t.Fatal("refreshed access token not returned")
	}
}

func TestAuthRefreshRequest(t *testing.T) {
	l := expiringLogin(t)
	server := newTokenServer(t, issue(t, rotated(t)))
	f := newAuthFixture(t, l.document(), server.URL)
	if _, err := f.credentials(t); err != nil {
		t.Fatal(err)
	}
	req := server.last()
	want := fmt.Sprintf(`{"grant_type":"refresh_token","client_id":"app_EMoamEEZ73f0CkXaXp7hrann","refresh_token":%q,"refresh_reason":"proactive_expiry"}`, l.Refresh)
	if req.Content != want || req.Header.Get("Content-Type") != "application/json" || req.Header.Get("Version") != "" {
		t.Fatalf("refresh request = %s %v", req.Content, req.Header)
	}
}

func TestAuthRefreshesAfterEightDaysWithoutExp(t *testing.T) {
	l := newTestLogin(t)
	l.Access = "opaque-" + randomHex(t, 16)
	l.LastRefresh = time.Now().Add(-8*24*time.Hour - time.Minute).UTC().Format(time.RFC3339Nano)
	server := newTokenServer(t, issue(t, rotated(t)))
	f := newAuthFixture(t, l.document(), server.URL)
	if _, err := f.credentials(t); err != nil {
		t.Fatal(err)
	}
	if reason := server.last().Body["refresh_reason"]; reason != "scheduled" {
		t.Fatalf("refresh reason = %q", reason)
	}
}

func TestAuthKeepsRecentLoginWithoutExp(t *testing.T) {
	l := newTestLogin(t)
	l.Access = "opaque-" + randomHex(t, 16)
	l.LastRefresh = time.Now().Add(-7 * 24 * time.Hour).UTC().Format(time.RFC3339Nano)
	f := newAuthFixture(t, l.document(), noTokenServer(t).URL)
	if _, err := f.credentials(t); err != nil {
		t.Fatal(err)
	}
}

func TestAuthPersistsRotatedTokens(t *testing.T) {
	l := expiringLogin(t)
	next := rotated(t)
	next["id_token"] = l.idToken(t)
	f := newAuthFixture(t, l.document(), newTokenServer(t, issue(t, next)).URL)
	if _, err := f.credentials(t); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Tokens map[string]string `json:"tokens"`
	}
	if err := json.Unmarshal([]byte(readFile(t, f.path)), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Tokens["access_token"] != next["access_token"] || doc.Tokens["refresh_token"] != next["refresh_token"] || doc.Tokens["id_token"] != next["id_token"] {
		t.Fatal("rotated tokens not persisted")
	}
}

func TestAuthKeepsFieldsTheResponseOmits(t *testing.T) {
	l := expiringLogin(t)
	next := map[string]string{"access_token": accessToken(t, time.Now().Add(time.Hour)), "refresh_token": "", "id_token": ""}
	f := newAuthFixture(t, l.document(), newTokenServer(t, issue(t, next)).URL)
	if _, err := f.credentials(t); err != nil {
		t.Fatal(err)
	}
	content := readFile(t, f.path)
	if !strings.Contains(content, l.Refresh) || !strings.Contains(content, l.ID) {
		t.Fatal("omitted fields were not kept")
	}
}

func TestAuthPreservesUnknownKeysAndOrder(t *testing.T) {
	l := expiringLogin(t)
	template := `{
  "zeta": [1, 2.50, {"b": true, "a": null}],
  "tokens": {
    "refresh_token": %q,
    "custom": {"x": "<&>"},
    "access_token": %q,
    "account_id": %q,
    "id_token": %q
  },
  "OPENAI_API_KEY": "sk-keep",
  "auth_mode": "chatgpt",
  "alpha": {}
}`
	next := rotated(t)
	server := newTokenServer(t, issue(t, next))
	f := newAuthFixture(t, fmt.Sprintf(template, l.Refresh, l.Access, l.AccountID, l.ID), server.URL)
	now := time.Date(2026, 12, 13, 10, 11, 12, 345, time.UTC)
	f.store.now = func() time.Time { return now }
	l.Access = accessToken(t, now.Add(30*time.Second))
	writeAuthFile(t, f.path, fmt.Sprintf(template, l.Refresh, l.Access, l.AccountID, l.ID))
	if _, err := f.credentials(t); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf(`{
  "zeta": [
    1,
    2.50,
    {
      "b": true,
      "a": null
    }
  ],
  "tokens": {
    "refresh_token": %q,
    "custom": {
      "x": "<&>"
    },
    "access_token": %q,
    "account_id": %q,
    "id_token": %q
  },
  "OPENAI_API_KEY": "sk-keep",
  "auth_mode": "chatgpt",
  "alpha": {},
  "last_refresh": "2026-12-13T10:11:12.000000345Z"
}`, next["refresh_token"], next["access_token"], l.AccountID, l.ID)
	if got := readFile(t, f.path); got != want {
		t.Fatalf("auth.json =\n%s\nwant\n%s", got, want)
	}
}

func TestAuthWritesPrivateFile(t *testing.T) {
	l := expiringLogin(t)
	f := newAuthFixture(t, l.document(), newTokenServer(t, issue(t, rotated(t))).URL)
	if _, err := f.credentials(t); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(f.path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v", info.Mode().Perm())
	}
}

func TestAuthBadRefreshResponseLeavesFile(t *testing.T) {
	cases := map[string]func(*testing.T) map[string]string{
		"empty fields": func(*testing.T) map[string]string {
			return map[string]string{"access_token": "", "refresh_token": "", "id_token": ""}
		},
		"undecodable id token": func(t *testing.T) map[string]string { r := rotated(t); r["id_token"] = "not-a-jwt"; return r },
	}
	for name, response := range cases {
		t.Run(name, func(t *testing.T) {
			l := expiringLogin(t)
			f := newAuthFixture(t, l.document(), newTokenServer(t, issue(t, response(t))).URL)
			before := readFile(t, f.path)
			_, err := f.credentials(t)
			wantAPIError(t, err, 500, "api_error", "")
			if readFile(t, f.path) != before {
				t.Fatal("auth.json changed")
			}
		})
	}
}

func TestAuthNonJSONRefreshResponseIsTransient(t *testing.T) {
	l := expiringLogin(t)
	f := newAuthFixture(t, l.document(), newTokenServer(t, failWith(200, "<html>")).URL)
	_, err := f.credentials(t)
	wantAPIError(t, err, 500, "api_error", "")
}

func TestAuthSharesOneRefreshAcrossConcurrentRequests(t *testing.T) {
	l := expiringLogin(t)
	next := rotated(t)
	arrived := make(chan struct{}, 1)
	release := make(chan struct{})
	server := newTokenServer(t, func(w http.ResponseWriter, req tokenRequest) {
		select {
		case arrived <- struct{}{}:
		default:
		}
		<-release
		issue(t, next)(w, req)
	})
	f := newAuthFixture(t, l.document(), server.URL)
	pin, err := f.store.Pin()
	if err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	results := make([]error, 8)
	for i := range results {
		ctx := context.Background()
		if i == 0 {
			ctx = cancelled
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, results[i] = f.store.Credentials(ctx, pin)
		}()
	}
	<-arrived
	time.Sleep(50 * time.Millisecond)
	cancel()
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()
	if server.count() != 1 {
		t.Fatalf("token requests = %d, want 1", server.count())
	}
}

func TestAuthCancelledWaiterStillPersists(t *testing.T) {
	l := expiringLogin(t)
	next := rotated(t)
	arrived := make(chan struct{}, 1)
	release := make(chan struct{})
	f := newAuthFixture(t, l.document(), newTokenServer(t, func(w http.ResponseWriter, req tokenRequest) {
		arrived <- struct{}{}
		<-release
		issue(t, next)(w, req)
	}).URL)
	pin, err := f.store.Pin()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() {
		_, err := f.store.Credentials(ctx, pin)
		done <- err
	}()
	<-arrived
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter error = %v", err)
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(readFile(t, f.path), next["access_token"]) {
		if time.Now().After(deadline) {
			t.Fatal("rotated tokens never persisted")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAuthUsesTokensCodexWroteBeforeRefresh(t *testing.T) {
	l := expiringLogin(t)
	f := newAuthFixture(t, l.document(), noTokenServer(t).URL)
	pin, err := f.store.Pin()
	if err != nil {
		t.Fatal(err)
	}
	l.Access = accessToken(t, time.Now().Add(time.Hour))
	l.Refresh = "rt_" + randomHex(t, 24)
	writeAuthFile(t, f.path, l.document())
	c, err := f.store.Credentials(context.Background(), pin)
	if err != nil {
		t.Fatal(err)
	}
	if c.AccessToken != l.Access {
		t.Fatal("tokens written by Codex not used")
	}
}

func TestAuthDoesNotOverwriteTokensChangedDuringRefresh(t *testing.T) {
	l := expiringLogin(t)
	codex := l
	codex.Access = accessToken(t, time.Now().Add(time.Hour))
	codex.Refresh = "rt_" + randomHex(t, 24)
	var path string
	server := newTokenServer(t, func(w http.ResponseWriter, req tokenRequest) {
		writeAuthFile(t, path, codex.document())
		issue(t, rotated(t))(w, req)
	})
	f := newAuthFixture(t, l.document(), server.URL)
	path = f.path
	if _, err := f.credentials(t); err != nil {
		t.Fatal(err)
	}
	if readFile(t, f.path) != codex.document() {
		t.Fatal("tokens written by Codex were overwritten")
	}
}

func TestAuthReturnsTokensChangedDuringRefresh(t *testing.T) {
	l := expiringLogin(t)
	codex := l
	codex.Access = accessToken(t, time.Now().Add(time.Hour))
	codex.Refresh = "rt_" + randomHex(t, 24)
	var path string
	server := newTokenServer(t, func(w http.ResponseWriter, req tokenRequest) {
		writeAuthFile(t, path, codex.document())
		issue(t, rotated(t))(w, req)
	})
	f := newAuthFixture(t, l.document(), server.URL)
	path = f.path
	c, err := f.credentials(t)
	if err != nil {
		t.Fatal(err)
	}
	if c.AccessToken != codex.Access {
		t.Fatal("tokens written by Codex not used")
	}
}

func TestAuthWriteIsAtomic(t *testing.T) {
	l := expiringLogin(t)
	server := newTokenServer(t, func(w http.ResponseWriter, req tokenRequest) {
		next := rotated(t)
		next["access_token"] = accessToken(t, time.Now().Add(30*time.Second))
		issue(t, next)(w, req)
	})
	f := newAuthFixture(t, l.document(), server.URL)
	stop := make(chan struct{})
	var invalid atomic.Int32
	var reads atomic.Int32
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			data, err := os.ReadFile(f.path)
			if err == nil {
				reads.Add(1)
				if !json.Valid(data) {
					invalid.Add(1)
				}
			}
		}
	}()
	for range 30 {
		if _, err := f.credentials(t); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	if server.count() != 30 || reads.Load() == 0 {
		t.Fatalf("refreshes = %d reads = %d", server.count(), reads.Load())
	}
	if invalid.Load() != 0 {
		t.Fatalf("reader saw invalid JSON %d times", invalid.Load())
	}
}

func holdLock(t *testing.T, home string, flags int) (*os.File, error) {
	t.Helper()
	file, err := os.OpenFile(filepath.Join(home, "auth.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(file.Fd()), flags); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

func TestAuthPersistWaitsForLock(t *testing.T) {
	l := expiringLogin(t)
	arrived := make(chan struct{}, 1)
	server := newTokenServer(t, func(w http.ResponseWriter, req tokenRequest) {
		arrived <- struct{}{}
		issue(t, rotated(t))(w, req)
	})
	f := newAuthFixture(t, l.document(), server.URL)
	lock, err := holdLock(t, f.home, syscall.LOCK_EX)
	if err != nil {
		t.Fatal(err)
	}
	before := readFile(t, f.path)
	done := make(chan error)
	go func() {
		_, err := f.credentials(t)
		done <- err
	}()
	<-arrived
	time.Sleep(300 * time.Millisecond)
	changed := readFile(t, f.path) != before
	lock.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("auth.json written while another process held auth.lock")
	}
}

func TestAuthCreatesPrivateLockFile(t *testing.T) {
	l := expiringLogin(t)
	f := newAuthFixture(t, l.document(), newTokenServer(t, issue(t, rotated(t))).URL)
	if _, err := f.credentials(t); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(f.home, "auth.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("lock mode = %v", info.Mode().Perm())
	}
}

func TestAuthKeepsSymlink(t *testing.T) {
	l := expiringLogin(t)
	next := rotated(t)
	f := newAuthFixture(t, "", newTokenServer(t, issue(t, next)).URL)
	target := filepath.Join(t.TempDir(), "real-auth.json")
	writeAuthFile(t, target, l.document())
	if err := os.Symlink(target, f.path); err != nil {
		t.Fatal(err)
	}
	if _, err := f.credentials(t); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(f.path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode()&os.ModeSymlink == 0 || !strings.Contains(readFile(t, target), next["access_token"]) {
		t.Fatal("symlink replaced or target not updated")
	}
}

func TestAuthRefusesReadOnlyFile(t *testing.T) {
	l := expiringLogin(t)
	server := newTokenServer(t, issue(t, rotated(t)))
	f := newAuthFixture(t, l.document(), server.URL)
	if err := os.Chmod(f.path, 0o400); err != nil {
		t.Fatal(err)
	}
	_, err := f.credentials(t)
	wantAPIError(t, err, 400, "invalid_request_error", unsafeFileMessage)
	if server.count() != 0 {
		t.Fatalf("token requests = %d", server.count())
	}
}

func TestAuthRefusesHardLinkedFile(t *testing.T) {
	l := expiringLogin(t)
	server := newTokenServer(t, issue(t, rotated(t)))
	f := newAuthFixture(t, l.document(), server.URL)
	if err := os.Link(f.path, filepath.Join(t.TempDir(), "other-link.json")); err != nil {
		t.Fatal(err)
	}
	_, err := f.credentials(t)
	wantAPIError(t, err, 400, "invalid_request_error", unsafeFileMessage)
	if server.count() != 0 {
		t.Fatalf("token requests = %d", server.count())
	}
}

func readOnlyHome(t *testing.T, f *authFixture) func() {
	t.Helper()
	lock, err := os.OpenFile(filepath.Join(f.home, "auth.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	lock.Close()
	if err := os.Chmod(f.home, 0o500); err != nil {
		t.Fatal(err)
	}
	restore := func() { _ = os.Chmod(f.home, 0o700) }
	t.Cleanup(restore)
	return restore
}

func TestAuthFailedWriteKeepsRotatedTokensPending(t *testing.T) {
	l := expiringLogin(t)
	next := rotated(t)
	server := newTokenServer(t, issue(t, next))
	f := newAuthFixture(t, l.document(), server.URL)
	readOnlyHome(t, f)
	if _, err := f.credentials(t); err != nil {
		t.Fatal(err)
	}
	c, err := f.credentials(t)
	if err != nil {
		t.Fatal(err)
	}
	if c.AccessToken != next["access_token"] || server.count() != 1 {
		t.Fatalf("pending tokens not used: requests = %d", server.count())
	}
}

func TestAuthNextRequestPersistsPendingTokens(t *testing.T) {
	l := expiringLogin(t)
	next := rotated(t)
	server := newTokenServer(t, issue(t, next))
	f := newAuthFixture(t, l.document(), server.URL)
	restore := readOnlyHome(t, f)
	if _, err := f.credentials(t); err != nil {
		t.Fatal(err)
	}
	restore()
	if _, err := f.credentials(t); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readFile(t, f.path), next["refresh_token"]) {
		t.Fatal("pending tokens not persisted")
	}
}

func TestAuthDropsPendingTokensWhenFileChanges(t *testing.T) {
	l := expiringLogin(t)
	server := newTokenServer(t, issue(t, rotated(t)))
	f := newAuthFixture(t, l.document(), server.URL)
	readOnlyHome(t, f)
	if _, err := f.credentials(t); err != nil {
		t.Fatal(err)
	}
	codex := l
	codex.Access = accessToken(t, time.Now().Add(time.Hour))
	codex.Refresh = "rt_" + randomHex(t, 24)
	if err := os.WriteFile(f.path, []byte(codex.document()), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := f.credentials(t)
	if err != nil {
		t.Fatal(err)
	}
	if c.AccessToken != codex.Access {
		t.Fatal("pending tokens used after the file changed")
	}
}

func reusedThen(t *testing.T, arrived chan<- struct{}) func(http.ResponseWriter, tokenRequest) {
	return func(w http.ResponseWriter, req tokenRequest) {
		if arrived != nil {
			arrived <- struct{}{}
		}
		failWith(401, `{"error":{"code":"refresh_token_reused","message":"already used"}}`)(w, req)
	}
}

func TestAuthReusedRecoversWhenFileChanges(t *testing.T) {
	t.Parallel()
	l := expiringLogin(t)
	arrived := make(chan struct{}, 1)
	f := newAuthFixture(t, l.document(), newTokenServer(t, reusedThen(t, arrived)).URL)
	codex := l
	codex.Access = accessToken(t, time.Now().Add(time.Hour))
	codex.Refresh = "rt_" + randomHex(t, 24)
	go func() {
		<-arrived
		time.Sleep(1500 * time.Millisecond)
		writeAuthFile(t, f.path, codex.document())
	}()
	c, err := f.credentials(t)
	if err != nil {
		t.Fatal(err)
	}
	if c.AccessToken != codex.Access {
		t.Fatal("tokens written by Codex not used")
	}
}

func TestAuthReusedUnchangedIsRetryable(t *testing.T) {
	t.Parallel()
	l := expiringLogin(t)
	f := newAuthFixture(t, l.document(), newTokenServer(t, reusedThen(t, nil)).URL)
	_, err := f.credentials(t)
	wantAPIError(t, err, 529, "overloaded_error", elsewhereMessage)
}

func TestAuthSecondReusedIsLoginExpired(t *testing.T) {
	t.Parallel()
	l := expiringLogin(t)
	f := newAuthFixture(t, l.document(), newTokenServer(t, reusedThen(t, nil)).URL)
	_, _ = f.credentials(t)
	_, err := f.credentials(t)
	wantAPIError(t, err, 400, "invalid_request_error", loginExpiredMessage)
}

func TestAuthReusedPollLeavesLockFree(t *testing.T) {
	t.Parallel()
	l := expiringLogin(t)
	arrived := make(chan struct{}, 1)
	f := newAuthFixture(t, l.document(), newTokenServer(t, reusedThen(t, arrived)).URL)
	locked := make(chan error, 1)
	go func() {
		<-arrived
		time.Sleep(time.Second)
		lock, err := holdLock(t, f.home, syscall.LOCK_EX|syscall.LOCK_NB)
		if lock != nil {
			lock.Close()
		}
		locked <- err
	}()
	_, _ = f.credentials(t)
	if err := <-locked; err != nil {
		t.Fatalf("second writer blocked during reused poll: %v", err)
	}
}

func TestAuthRejectedRefreshIsLoginExpired(t *testing.T) {
	cases := map[string]func(http.ResponseWriter, tokenRequest){
		"invalid grant": failWith(400, `{"error":"invalid_grant"}`),
		"expired":       failWith(400, `{"error":{"code":"refresh_token_expired"}}`),
		"invalidated":   failWith(400, `{"code":"REFRESH_TOKEN_INVALIDATED"}`),
		"unauthorized":  failWith(401, `{}`),
	}
	for name, respond := range cases {
		t.Run(name, func(t *testing.T) {
			l := expiringLogin(t)
			f := newAuthFixture(t, l.document(), newTokenServer(t, respond).URL)
			_, err := f.credentials(t)
			wantAPIError(t, err, 400, "invalid_request_error", loginExpiredMessage)
		})
	}
}

func TestAuthRejectedRefreshUsesTokensChangedOnDisk(t *testing.T) {
	l := expiringLogin(t)
	codex := l
	codex.Access = accessToken(t, time.Now().Add(time.Hour))
	codex.Refresh = "rt_" + randomHex(t, 24)
	var path string
	f := newAuthFixture(t, l.document(), newTokenServer(t, func(w http.ResponseWriter, req tokenRequest) {
		writeAuthFile(t, path, codex.document())
		failWith(400, `{"error":"invalid_grant"}`)(w, req)
	}).URL)
	path = f.path
	c, err := f.credentials(t)
	if err != nil {
		t.Fatal(err)
	}
	if c.AccessToken != codex.Access {
		t.Fatal("tokens written by Codex not used")
	}
}

func TestAuthServerErrorIsTransient(t *testing.T) {
	l := expiringLogin(t)
	f := newAuthFixture(t, l.document(), newTokenServer(t, failWith(503, `{"error":"temporarily_unavailable"}`)).URL)
	_, err := f.credentials(t)
	wantAPIError(t, err, 500, "api_error", "ChatGPT login refresh failed (http 503: temporarily_unavailable).")
}

func TestAuthUnknownRefreshCodeIsReducedToUnknown(t *testing.T) {
	l := expiringLogin(t)
	f := newAuthFixture(t, l.document(), newTokenServer(t, failWith(400, `{"error":"something_new"}`)).URL)
	_, err := f.credentials(t)
	wantAPIError(t, err, 500, "api_error", "ChatGPT login refresh failed (http 400: unknown).")
}

func TestAuthTokenRedirectIsNotFollowed(t *testing.T) {
	var target atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { target.Add(1) }))
	defer elsewhere.Close()
	l := expiringLogin(t)
	f := newAuthFixture(t, l.document(), newTokenServer(t, func(w http.ResponseWriter, _ tokenRequest) {
		w.Header().Set("Location", elsewhere.URL)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}).URL)
	_, err := f.credentials(t)
	wantAPIError(t, err, 500, "api_error", "")
	if target.Load() != 0 {
		t.Fatal("redirect target received the refresh request")
	}
}

type backend struct {
	*httptest.Server
	mu     sync.Mutex
	tokens []string
	answer func(n int, w http.ResponseWriter)
}

func newBackend(t *testing.T, answer func(n int, w http.ResponseWriter)) *backend {
	b := &backend{answer: answer}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		b.tokens = append(b.tokens, strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		n := len(b.tokens)
		b.mu.Unlock()
		b.answer(n, w)
	}))
	t.Cleanup(b.Close)
	return b
}

func (b *backend) seen() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.tokens...)
}

func sendTo(url string) func(Credentials) (*http.Response, error) {
	client := gatewayHTTPClient()
	return func(c Credentials) (*http.Response, error) {
		req, err := http.NewRequest(http.MethodPost, url, strings.NewReader("{}"))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+c.AccessToken)
		return client.Do(req)
	}
}

func (f *authFixture) send(t *testing.T, url string) (*http.Response, error) {
	t.Helper()
	pin, err := f.store.Pin()
	if err != nil {
		t.Fatal(err)
	}
	resp, err := f.store.Send(context.Background(), pin, sendTo(url))
	if resp != nil {
		resp.Body.Close()
	}
	return resp, err
}

func TestAuthRecoversFromUnauthorized(t *testing.T) {
	l := newTestLogin(t)
	next := rotated(t)
	server := newTokenServer(t, issue(t, next))
	b := newBackend(t, func(n int, w http.ResponseWriter) {
		if n == 1 {
			w.WriteHeader(401)
		}
	})
	f := newAuthFixture(t, l.document(), server.URL)
	resp, err := f.send(t, b.URL)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("send = %v %v", resp, err)
	}
	seen := b.seen()
	if len(seen) != 2 || seen[0] != l.Access || seen[1] != next["access_token"] || server.last().Body["refresh_reason"] != "unauthorized_recovery" {
		t.Fatalf("backend requests = %d, reason = %q", len(seen), server.last().Body["refresh_reason"])
	}
}

func TestAuthUnauthorizedUsesTokenChangedOnDisk(t *testing.T) {
	l := newTestLogin(t)
	codex := l
	codex.Access = accessToken(t, time.Now().Add(time.Hour))
	server := noTokenServer(t)
	var path string
	b := newBackend(t, func(n int, w http.ResponseWriter) {
		if n == 1 {
			writeAuthFile(t, path, codex.document())
			w.WriteHeader(401)
		}
	})
	f := newAuthFixture(t, l.document(), server.URL)
	path = f.path
	if _, err := f.send(t, b.URL); err != nil {
		t.Fatal(err)
	}
	if seen := b.seen(); len(seen) != 2 || seen[1] != codex.Access {
		t.Fatal("retry did not use the token Codex wrote")
	}
}

func TestAuthSecondUnauthorizedIsLoginExpired(t *testing.T) {
	l := newTestLogin(t)
	b := newBackend(t, func(_ int, w http.ResponseWriter) { w.WriteHeader(401) })
	f := newAuthFixture(t, l.document(), newTokenServer(t, issue(t, rotated(t))).URL)
	_, err := f.send(t, b.URL)
	wantAPIError(t, err, 400, "invalid_request_error", loginExpiredMessage)
}

func TestAuthAccountChangeMidRequestIsNotResent(t *testing.T) {
	l := newTestLogin(t)
	other := newTestLogin(t)
	var path string
	b := newBackend(t, func(_ int, w http.ResponseWriter) {
		writeAuthFile(t, path, other.document())
		w.WriteHeader(401)
	})
	f := newAuthFixture(t, l.document(), noTokenServer(t).URL)
	path = f.path
	_, err := f.send(t, b.URL)
	wantAPIError(t, err, 400, "invalid_request_error", accountChangedMessage)
	if n := len(b.seen()); n != 1 {
		t.Fatalf("backend requests = %d, want 1", n)
	}
}

func TestAuthAccountChangeBeforeCredentials(t *testing.T) {
	l := newTestLogin(t)
	f := newAuthFixture(t, l.document(), noTokenServer(t).URL)
	pin, err := f.store.Pin()
	if err != nil {
		t.Fatal(err)
	}
	writeAuthFile(t, f.path, newTestLogin(t).document())
	_, err = f.store.Credentials(context.Background(), pin)
	wantAPIError(t, err, 400, "invalid_request_error", accountChangedMessage)
}

func TestAuthBackendRedirectIsNotFollowed(t *testing.T) {
	var target atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { target.Add(1) }))
	defer elsewhere.Close()
	b := newBackend(t, func(_ int, w http.ResponseWriter) {
		w.Header().Set("Location", elsewhere.URL)
		w.WriteHeader(http.StatusTemporaryRedirect)
	})
	f := newAuthFixture(t, newTestLogin(t).document(), noTokenServer(t).URL)
	if _, err := f.send(t, b.URL); err != nil {
		t.Fatal(err)
	}
	if target.Load() != 0 {
		t.Fatal("redirect target received the request")
	}
}

var jwtShape = regexp.MustCompile(`eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]*`)

func TestAuthErrorsAndLogsCarryNoTokenText(t *testing.T) {
	l := expiringLogin(t)
	body := fmt.Sprintf(`{"error":%q,"error_description":%q}`, l.Refresh+" "+l.Access, "token "+l.ID)
	f := newAuthFixture(t, l.document(), newTokenServer(t, failWith(400, body)).URL)
	_, err := f.credentials(t)
	if err == nil {
		t.Fatal("refresh failure not reported")
	}
	text := err.Error() + "\n" + f.logs.String()
	if strings.Contains(text, l.Refresh) || jwtShape.MatchString(text) {
		t.Fatalf("token text leaked: %s", text)
	}
}

func TestAuthRedactsTokens(t *testing.T) {
	l := newTestLogin(t)
	f := newAuthFixture(t, l.document(), noTokenServer(t).URL)
	if _, err := f.credentials(t); err != nil {
		t.Fatal(err)
	}
	stray := testJWT(t, map[string]any{"sub": "x"})
	got := f.store.Redact("refresh " + l.Refresh + " access " + l.Access + " id " + l.ID + " other " + stray)
	if strings.Contains(got, l.Refresh) || jwtShape.MatchString(got) {
		t.Fatalf("redacted = %s", got)
	}
}

func TestTokenEndpointSeam(t *testing.T) {
	cases := []struct {
		livecheck, url, want string
	}{
		{"", "", "https://auth.openai.com/oauth/token"},
		{"", "http://127.0.0.1:1/token", "https://auth.openai.com/oauth/token"},
		{"1", "http://127.0.0.1:1/token", "http://127.0.0.1:1/token"},
	}
	for _, c := range cases {
		t.Run(c.livecheck+c.url, func(t *testing.T) {
			t.Setenv("ASTRA_LIVECHECK", c.livecheck)
			t.Setenv("ASTRA_TOKEN_URL", c.url)
			if got := tokenEndpoint(); got != c.want {
				t.Fatalf("token endpoint = %s, want %s", got, c.want)
			}
		})
	}
}

func eventually(timeout time.Duration, cond func() bool) bool {
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
	return true
}

func waitForFlight(t *testing.T, s *AuthStore) {
	t.Helper()
	running := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return len(s.flights) > 0
	}
	if !eventually(2*time.Second, running) {
		t.Fatal("no refresh flight started")
	}
	time.Sleep(50 * time.Millisecond)
}

func cancellableStore(f *authFixture) context.CancelFunc {
	ctx, cancel := context.WithCancel(context.Background())
	f.store.ctx = ctx
	return cancel
}

func pendingFixture(t *testing.T, server func(*testing.T) *tokenServer) (*authFixture, func()) {
	t.Helper()
	l := expiringLogin(t)
	f := newAuthFixture(t, l.document(), server(t).URL)
	restore := readOnlyHome(t, f)
	if _, err := f.credentials(t); err != nil {
		t.Fatal(err)
	}
	return f, restore
}

func TestAuthPendingRefreshTokenSurvivesConcurrentRequest(t *testing.T) {
	first := rotated(t)
	first["access_token"] = accessToken(t, time.Now().Add(30*time.Second))
	second := rotated(t)
	arrived := make(chan struct{})
	release := make(chan struct{})
	var n atomic.Int32
	f, restore := pendingFixture(t, func(t *testing.T) *tokenServer {
		return newTokenServer(t, func(w http.ResponseWriter, req tokenRequest) {
			switch n.Add(1) {
			case 1:
				issue(t, first)(w, req)
			case 2:
				arrived <- struct{}{}
				<-release
				issue(t, second)(w, req)
			default:
				failWith(400, `{"error":"something_new"}`)(w, req)
			}
		})
	})
	pin, err := f.store.Pin()
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	call := func() {
		defer wg.Done()
		_, _ = f.store.Credentials(context.Background(), pin)
	}
	wg.Add(2)
	go call()
	<-arrived
	restore()
	go call()
	eventually(500*time.Millisecond, func() bool { return strings.Contains(readFile(t, f.path), first["refresh_token"]) })
	close(release)
	wg.Wait()
	if !strings.Contains(readFile(t, f.path), second["refresh_token"]) {
		t.Fatal("live refresh token lost")
	}
}

func onlyRefreshToken(t *testing.T) map[string]string {
	return map[string]string{"refresh_token": "rt_" + randomHex(t, 24)}
}

func TestAuthResponseWithoutAccessTokenPersistsRotatedRefresh(t *testing.T) {
	l := expiringLogin(t)
	next := onlyRefreshToken(t)
	f := newAuthFixture(t, l.document(), newTokenServer(t, issue(t, next)).URL)
	_, _ = f.credentials(t)
	if !strings.Contains(readFile(t, f.path), next["refresh_token"]) {
		t.Fatal("rotated refresh token not persisted")
	}
}

func TestAuthResponseWithoutAccessTokenKeepsUsableAccessToken(t *testing.T) {
	l := expiringLogin(t)
	f := newAuthFixture(t, l.document(), newTokenServer(t, issue(t, onlyRefreshToken(t))).URL)
	c, err := f.credentials(t)
	if err != nil || c.AccessToken != l.Access {
		t.Fatalf("old access token not kept: %v", err)
	}
}

func expiredLogin(t *testing.T) testLogin {
	l := newTestLogin(t)
	l.Access = accessToken(t, time.Now().Add(-time.Minute))
	return l
}

func TestAuthResponseWithoutAccessTokenFailsWhenOldExpired(t *testing.T) {
	l := expiredLogin(t)
	f := newAuthFixture(t, l.document(), newTokenServer(t, issue(t, onlyRefreshToken(t))).URL)
	_, err := f.credentials(t)
	wantAPIError(t, err, 500, "api_error", "")
}

func TestAuthResponseWithoutAccessTokenPersistsBeforeFailing(t *testing.T) {
	l := expiredLogin(t)
	next := onlyRefreshToken(t)
	f := newAuthFixture(t, l.document(), newTokenServer(t, issue(t, next)).URL)
	_, _ = f.credentials(t)
	if !strings.Contains(readFile(t, f.path), next["refresh_token"]) {
		t.Fatal("rotated refresh token not persisted")
	}
}

func chmodDuringRefresh(t *testing.T, mode os.FileMode, next map[string]string) (*authFixture, *tokenServer) {
	t.Helper()
	l := expiringLogin(t)
	var path string
	var n atomic.Int32
	server := newTokenServer(t, func(w http.ResponseWriter, req tokenRequest) {
		if n.Add(1) > 1 {
			failWith(400, `{"error":"something_new"}`)(w, req)
			return
		}
		_ = os.Chmod(path, mode)
		issue(t, next)(w, req)
	})
	f := newAuthFixture(t, l.document(), server.URL)
	path = f.path
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	return f, server
}

func TestAuthFileTurnedReadOnlyDuringRefreshStillAnswers(t *testing.T) {
	next := rotated(t)
	f, _ := chmodDuringRefresh(t, 0o400, next)
	c, err := f.credentials(t)
	if err != nil || c.AccessToken != next["access_token"] {
		t.Fatalf("rotated access token not returned: %v", err)
	}
}

func TestAuthFileTurnedReadOnlyDuringRefreshIsNotReplaced(t *testing.T) {
	f, _ := chmodDuringRefresh(t, 0o400, rotated(t))
	before := readFile(t, f.path)
	_, _ = f.credentials(t)
	if readFile(t, f.path) != before {
		t.Fatal("read-only auth.json was replaced")
	}
}

func TestAuthFileTurnedReadOnlyDuringRefreshPersistsLater(t *testing.T) {
	next := rotated(t)
	f, _ := chmodDuringRefresh(t, 0o400, next)
	_, _ = f.credentials(t)
	if err := os.Chmod(f.path, 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = f.credentials(t)
	if !strings.Contains(readFile(t, f.path), next["refresh_token"]) {
		t.Fatal("pending rotated tokens not persisted")
	}
}

func TestAuthFailedRereadUnderLockKeepsRotatedTokens(t *testing.T) {
	next := rotated(t)
	f, _ := chmodDuringRefresh(t, 0, next)
	c, err := f.credentials(t)
	if err != nil || c.AccessToken != next["access_token"] {
		t.Fatalf("rotated access token not returned: %v", err)
	}
}

func TestAuthEveryWaiterGetsTheRefreshedToken(t *testing.T) {
	l := expiringLogin(t)
	next := rotated(t)
	arrived := make(chan struct{}, 1)
	release := make(chan struct{})
	server := newTokenServer(t, func(w http.ResponseWriter, req tokenRequest) {
		select {
		case arrived <- struct{}{}:
		default:
		}
		<-release
		issue(t, next)(w, req)
	})
	f := newAuthFixture(t, l.document(), server.URL)
	pin, err := f.store.Pin()
	if err != nil {
		t.Fatal(err)
	}
	results := make([]Credentials, 6)
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], _ = f.store.Credentials(context.Background(), pin)
		}()
	}
	<-arrived
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	for i, c := range results {
		if c.AccessToken != next["access_token"] {
			t.Fatalf("waiter %d did not get the refreshed token", i)
		}
	}
}

func TestAuthRejectedRefreshRereadWaitsForLock(t *testing.T) {
	l := expiringLogin(t)
	codex := l
	codex.Access = accessToken(t, time.Now().Add(time.Hour))
	codex.Refresh = "rt_" + randomHex(t, 24)
	var home, path string
	server := newTokenServer(t, func(w http.ResponseWriter, req tokenRequest) {
		lock, err := holdLock(t, home, syscall.LOCK_EX)
		if err != nil {
			t.Error(err)
		}
		go func() {
			time.Sleep(200 * time.Millisecond)
			writeAuthFile(t, path, codex.document())
			lock.Close()
		}()
		failWith(400, `{"error":"invalid_grant"}`)(w, req)
	})
	f := newAuthFixture(t, l.document(), server.URL)
	home, path = f.home, f.path
	c, err := f.credentials(t)
	if err != nil || c.AccessToken != codex.Access {
		t.Fatalf("tokens written under auth.lock not used: %v", err)
	}
}

func TestAuthDoesNotOverwriteAccessTokenChangedDuringRefresh(t *testing.T) {
	l := expiringLogin(t)
	codex := l
	codex.Access = accessToken(t, time.Now().Add(time.Hour))
	var path string
	server := newTokenServer(t, func(w http.ResponseWriter, req tokenRequest) {
		writeAuthFile(t, path, codex.document())
		issue(t, rotated(t))(w, req)
	})
	f := newAuthFixture(t, l.document(), server.URL)
	path = f.path
	_, _ = f.credentials(t)
	if readFile(t, f.path) != codex.document() {
		t.Fatal("access token written by Codex was overwritten")
	}
}

func TestAuthRedactsOpaqueTokens(t *testing.T) {
	l := newTestLogin(t)
	l.Access = "opaque-access-" + randomHex(t, 16)
	l.Refresh = "opaque-refresh-" + randomHex(t, 16)
	l.ID = "opaque-id-" + randomHex(t, 16)
	f := newAuthFixture(t, l.document(), noTokenServer(t).URL)
	if _, err := f.credentials(t); err != nil {
		t.Fatal(err)
	}
	for name, secret := range map[string]string{"access": l.Access, "refresh": l.Refresh, "id": l.ID} {
		t.Run(name, func(t *testing.T) {
			if strings.Contains(f.store.Redact("before "+secret+" after"), secret) {
				t.Fatal("token not redacted")
			}
		})
	}
}

func TestAuthRefreshesExpiringTokensCodexWroteBeforeRefresh(t *testing.T) {
	l := expiringLogin(t)
	codex := l
	codex.Access = accessToken(t, time.Now().Add(30*time.Second))
	codex.Refresh = "rt_" + randomHex(t, 24)
	server := newTokenServer(t, issue(t, rotated(t)))
	f := newAuthFixture(t, l.document(), server.URL)
	pin, err := f.store.Pin()
	if err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	f.store.now = func() time.Time {
		once.Do(func() { writeAuthFile(t, f.path, codex.document()) })
		return time.Now()
	}
	_, _ = f.store.Credentials(context.Background(), pin)
	if server.count() != 1 || server.last().Body["refresh_token"] != codex.Refresh {
		t.Fatalf("expiring tokens written by Codex were not refreshed: requests = %d", server.count())
	}
}

func reusedSendFixture(t *testing.T, switchAfter time.Duration) (*authFixture, *backend, error) {
	t.Helper()
	l := newTestLogin(t)
	other := newTestLogin(t)
	var path string
	server := newTokenServer(t, func(w http.ResponseWriter, req tokenRequest) {
		if switchAfter == 0 {
			writeAuthFile(t, path, other.document())
		} else {
			go func() {
				time.Sleep(switchAfter)
				writeAuthFile(t, path, other.document())
			}()
		}
		failWith(401, `{"error":{"code":"refresh_token_reused"}}`)(w, req)
	})
	b := newBackend(t, func(n int, w http.ResponseWriter) {
		if n == 1 {
			w.WriteHeader(401)
		}
	})
	f := newAuthFixture(t, l.document(), server.URL)
	path = f.path
	_, err := f.send(t, b.URL)
	return f, b, err
}

func TestAuthAccountSwitchDuringRefreshIsAccountChanged(t *testing.T) {
	_, _, err := reusedSendFixture(t, 0)
	wantAPIError(t, err, 400, "invalid_request_error", accountChangedMessage)
}

func TestAuthAccountSwitchDuringReusedPollIsAccountChanged(t *testing.T) {
	t.Parallel()
	_, _, err := reusedSendFixture(t, 700*time.Millisecond)
	wantAPIError(t, err, 400, "invalid_request_error", accountChangedMessage)
}

func TestAuthAccountSwitchDuringReusedPollIsNotResent(t *testing.T) {
	t.Parallel()
	_, b, _ := reusedSendFixture(t, 700*time.Millisecond)
	if n := len(b.seen()); n != 1 {
		t.Fatalf("backend requests = %d, want 1", n)
	}
}

func windowFixture(t *testing.T, left time.Duration, server *tokenServer) *authFixture {
	now := time.Now().Truncate(time.Second)
	l := newTestLogin(t)
	l.Access = accessToken(t, now.Add(left))
	f := newAuthFixture(t, l.document(), server.URL)
	f.store.now = func() time.Time { return now }
	return f
}

func TestAuthRefreshWindowIncludes59Seconds(t *testing.T) {
	server := newTokenServer(t, issue(t, rotated(t)))
	f := windowFixture(t, 59*time.Second, server)
	_, _ = f.credentials(t)
	if server.count() != 1 {
		t.Fatalf("token requests = %d, want 1", server.count())
	}
}

func TestAuthRefreshWindowExcludes61Seconds(t *testing.T) {
	server := newTokenServer(t, issue(t, rotated(t)))
	f := windowFixture(t, 61*time.Second, server)
	_, _ = f.credentials(t)
	if server.count() != 0 {
		t.Fatalf("token requests = %d, want 0", server.count())
	}
}

func TestAuthRelativeSymlinkThroughSymlinkedHome(t *testing.T) {
	l := expiringLogin(t)
	server := newTokenServer(t, issue(t, rotated(t)))
	root := t.TempDir()
	realHome := filepath.Join(root, "data", "codex-home")
	secrets := filepath.Join(root, "data", "secrets")
	for _, dir := range []string{realHome, secrets, filepath.Join(root, "home")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeAuthFile(t, filepath.Join(secrets, "auth.json"), l.document())
	if err := os.Symlink("../secrets/auth.json", filepath.Join(realHome, "auth.json")); err != nil {
		t.Fatal(err)
	}
	linkHome := filepath.Join(root, "home", ".codex")
	if err := os.Symlink(realHome, linkHome); err != nil {
		t.Fatal(err)
	}
	f := &authFixture{home: linkHome, path: filepath.Join(linkHome, "auth.json"), store: NewAuthStore(context.Background(), linkHome, gatewayHTTPClient(), server.URL)}
	if _, err := f.credentials(t); err != nil {
		t.Fatal(err)
	}
}

func TestAuthStuckLockHolderReleasesOnShutdown(t *testing.T) {
	l := expiringLogin(t)
	arrived := make(chan struct{}, 1)
	server := newTokenServer(t, func(w http.ResponseWriter, req tokenRequest) {
		arrived <- struct{}{}
		issue(t, rotated(t))(w, req)
	})
	f := newAuthFixture(t, l.document(), server.URL)
	shutdown := cancellableStore(f)
	lock, err := holdLock(t, f.home, syscall.LOCK_EX)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })
	done := make(chan error, 1)
	go func() {
		_, err := f.credentials(t)
		done <- err
	}()
	<-arrived
	time.Sleep(100 * time.Millisecond)
	shutdown()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("request still waits for auth.lock after shutdown")
	}
}

func TestAuthReusedPollStopsOnShutdown(t *testing.T) {
	t.Parallel()
	l := expiringLogin(t)
	arrived := make(chan struct{}, 1)
	f := newAuthFixture(t, l.document(), newTokenServer(t, reusedThen(t, arrived)).URL)
	shutdown := cancellableStore(f)
	go func() {
		<-arrived
		time.Sleep(300 * time.Millisecond)
		shutdown()
	}()
	start := time.Now()
	_, _ = f.credentials(t)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("reused poll ran %v after shutdown", elapsed)
	}
}

func TestAuthReusedPollUsesStoreClock(t *testing.T) {
	t.Parallel()
	l := expiringLogin(t)
	arrived := make(chan struct{}, 1)
	f := newAuthFixture(t, l.document(), newTokenServer(t, reusedThen(t, arrived)).URL)
	var skew atomic.Int64
	f.store.now = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
	go func() {
		<-arrived
		time.Sleep(300 * time.Millisecond)
		skew.Store(int64(time.Minute))
	}()
	start := time.Now()
	_, _ = f.credentials(t)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("reused poll ignored the store clock for %v", elapsed)
	}
}

func TestAuthUnauthorizedWaiterRefreshesAfterJoiningAnotherFlight(t *testing.T) {
	first := rotated(t)
	second := rotated(t)
	var n atomic.Int32
	f, restore := pendingFixture(t, func(t *testing.T) *tokenServer {
		return newTokenServer(t, func(w http.ResponseWriter, req tokenRequest) {
			if n.Add(1) == 1 {
				issue(t, first)(w, req)
				return
			}
			issue(t, second)(w, req)
		})
	})
	restore()
	lock, err := holdLock(t, f.home, syscall.LOCK_EX)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })
	pin, err := f.store.Pin()
	if err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = f.store.Credentials(context.Background(), pin) }()
	waitForFlight(t, f.store)
	result := make(chan Credentials, 1)
	go func() {
		c, _ := f.store.Unauthorized(context.Background(), pin, first["access_token"])
		result <- c
	}()
	time.Sleep(50 * time.Millisecond)
	lock.Close()
	if c := <-result; c.AccessToken != second["access_token"] {
		t.Fatal("401 waiter got back the token it reported as failed")
	}
}

func TestAuthPendingFallbackKeepsPinnedIdentity(t *testing.T) {
	f, restore := pendingFixture(t, func(t *testing.T) *tokenServer { return newTokenServer(t, issue(t, rotated(t))) })
	restore()
	shutdown := cancellableStore(f)
	lock, err := holdLock(t, f.home, syscall.LOCK_EX)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })
	pin, err := f.store.Pin()
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan Credentials, 1)
	go func() {
		c, _ := f.store.Credentials(context.Background(), pin)
		result <- c
	}()
	waitForFlight(t, f.store)
	writeAuthFile(t, f.path, newTestLogin(t).document())
	if _, err := f.store.Pin(); err != nil {
		t.Fatal(err)
	}
	shutdown()
	if c := <-result; c.Identity != pin {
		t.Fatalf("pending fallback answered for another identity")
	}
}

func TestAuthUnreadableFileIsTransient(t *testing.T) {
	f := newAuthFixture(t, newTestLogin(t).document(), noTokenServer(t).URL)
	if err := os.Chmod(f.path, 0); err != nil {
		t.Fatal(err)
	}
	_, err := f.credentials(t)
	wantAPIError(t, err, 500, "api_error", "cannot read auth.json")
}

func TestAuthAccountSwitchWhilePendingWaitsForLockIsAccountChanged(t *testing.T) {
	f, restore := pendingFixture(t, func(t *testing.T) *tokenServer { return newTokenServer(t, issue(t, rotated(t))) })
	restore()
	lock, err := holdLock(t, f.home, syscall.LOCK_EX)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { lock.Close() })
	pin, err := f.store.Pin()
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := f.store.Credentials(context.Background(), pin)
		result <- err
	}()
	waitForFlight(t, f.store)
	writeAuthFile(t, f.path, newTestLogin(t).document())
	lock.Close()
	wantAPIError(t, <-result, 400, "invalid_request_error", accountChangedMessage)
}

func TestAuthAccountSwitchDuringSuccessfulRefreshIsAccountChanged(t *testing.T) {
	l := expiringLogin(t)
	var path string
	server := newTokenServer(t, func(w http.ResponseWriter, req tokenRequest) {
		writeAuthFile(t, path, newTestLogin(t).document())
		issue(t, rotated(t))(w, req)
	})
	f := newAuthFixture(t, l.document(), server.URL)
	path = f.path
	_, err := f.credentials(t)
	wantAPIError(t, err, 400, "invalid_request_error", accountChangedMessage)
}

func TestAuthDropsPendingTokensWhenFileChangesAndLockFails(t *testing.T) {
	f, restore := pendingFixture(t, func(t *testing.T) *tokenServer { return newTokenServer(t, issue(t, rotated(t))) })
	restore()
	codex := newTestLogin(t)
	pin, err := f.store.Pin()
	if err != nil {
		t.Fatal(err)
	}
	codex.AccountID, codex.UserID = pin.AccountID, pin.UserID
	codex.ID = codex.idToken(t)
	writeAuthFile(t, f.path, codex.document())
	lockPath := filepath.Join(f.home, "auth.lock")
	if err := os.Chmod(lockPath, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(lockPath, 0o600) })
	c, err := f.credentials(t)
	if err != nil || c.AccessToken != codex.Access {
		t.Fatalf("pending tokens used after the file changed: %v", err)
	}
}

func TestAuthSlowTokenEndpointIsAwaited(t *testing.T) {
	t.Parallel()
	l := expiringLogin(t)
	next := rotated(t)
	f := newAuthFixture(t, l.document(), newTokenServer(t, func(w http.ResponseWriter, req tokenRequest) {
		time.Sleep(1500 * time.Millisecond)
		issue(t, next)(w, req)
	}).URL)
	c, err := f.credentials(t)
	if err != nil || c.AccessToken != next["access_token"] {
		t.Fatalf("slow refresh not awaited: %v", err)
	}
}

func settledThenUnauthorized(t *testing.T) (*authFixture, Credentials, map[string]string) {
	t.Helper()
	first, second := rotated(t), rotated(t)
	var n atomic.Int32
	f, restore := pendingFixture(t, func(t *testing.T) *tokenServer {
		return newTokenServer(t, func(w http.ResponseWriter, req tokenRequest) {
			if n.Add(1) == 1 {
				issue(t, first)(w, req)
				return
			}
			issue(t, second)(w, req)
		})
	})
	restore()
	pin, err := f.store.Pin()
	if err != nil {
		t.Fatal(err)
	}
	c, err := f.store.Unauthorized(context.Background(), pin, first["access_token"])
	if err != nil || n.Load() != 2 {
		t.Fatalf("refreshes = %d, err = %v", n.Load(), err)
	}
	return f, c, second
}

func TestAuthRefreshAfterSettlingPendingTokensPersistsTheNewRotation(t *testing.T) {
	f, _, second := settledThenUnauthorized(t)
	if !strings.Contains(readFile(t, f.path), second["refresh_token"]) {
		t.Fatal("second rotation lost")
	}
}

func TestAuthRefreshAfterSettlingPendingTokensReturnsTheNewAccessToken(t *testing.T) {
	_, c, second := settledThenUnauthorized(t)
	if c.AccessToken != second["access_token"] {
		t.Fatal("rejected access token returned again")
	}
}

func TestAuthPendingTokensOfAnotherUserAreAccountChanged(t *testing.T) {
	l := expiringLogin(t)
	other := l
	other.UserID = "user-" + randomHex(t, 6)
	next := rotated(t)
	next["id_token"] = other.idToken(t)
	f := newAuthFixture(t, l.document(), newTokenServer(t, issue(t, next)).URL)
	readOnlyHome(t, f)
	_, err := f.credentials(t)
	wantAPIError(t, err, 400, "invalid_request_error", accountChangedMessage)
}

func TestAuthBlankTokenInRefreshResponseCountsAsAbsent(t *testing.T) {
	l := expiringLogin(t)
	next := rotated(t)
	next["access_token"] = "   "
	f := newAuthFixture(t, l.document(), newTokenServer(t, issue(t, next)).URL)
	_, _ = f.credentials(t)
	if _, err := f.store.Pin(); err != nil {
		t.Fatalf("auth.json unreadable after the refresh: %v", err)
	}
}

func TestAuthRefreshWindowIncludesExactly60Seconds(t *testing.T) {
	server := newTokenServer(t, issue(t, rotated(t)))
	f := windowFixture(t, 60*time.Second, server)
	_, _ = f.credentials(t)
	if server.count() != 1 {
		t.Fatalf("token requests = %d, want 1", server.count())
	}
}

func TestAuthFailedSyncLeavesTheFileUnchanged(t *testing.T) {
	syncFile = func(*os.File) error { return errors.New("sync failed") }
	t.Cleanup(func() { syncFile = (*os.File).Sync })
	l := expiringLogin(t)
	f := newAuthFixture(t, l.document(), newTokenServer(t, issue(t, rotated(t))).URL)
	before := readFile(t, f.path)
	_, _ = f.credentials(t)
	if readFile(t, f.path) != before {
		t.Fatal("auth.json replaced although the temp file was not synced")
	}
}

func settledThenRejected(t *testing.T) error {
	t.Helper()
	tokens := newTokenServer(t, failWith(400, `{"error":"invalid_grant"}`))
	f := newAuthFixture(t, newTestLogin(t).document(), tokens.URL)
	pin, err := f.store.Pin()
	if err != nil {
		t.Fatal(err)
	}
	st, err := f.store.load(true)
	if err != nil {
		t.Fatal(err)
	}
	next := rotated(t)
	f.store.pending = (*pendingTokens)(nil).rotate(st, tokenResponse{AccessToken: next["access_token"], RefreshToken: next["refresh_token"]}, time.Now())
	_, err = f.store.Unauthorized(context.Background(), pin, next["access_token"])
	return err
}

func TestAuthRejectedRefreshAfterSettlingPendingTokensIsLoginExpired(t *testing.T) {
	wantAPIError(t, settledThenRejected(t), 400, "invalid_request_error", loginExpiredMessage)
}
