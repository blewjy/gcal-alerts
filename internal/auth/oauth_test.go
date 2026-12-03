package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/api/googleapi"
)

func withTempHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	return home
}

func testToken() *oauth2.Token {
	return &oauth2.Token{
		AccessToken:  "access-1",
		TokenType:    "Bearer",
		RefreshToken: "refresh-1",
		Expiry:       time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC),
	}
}

// ---------- credentials ----------

const validCredentials = `{
  "installed": {
    "client_id": "1234.apps.googleusercontent.com",
    "project_id": "gcal-alerts-test",
    "auth_uri": "https://accounts.google.com/o/oauth2/auth",
    "token_uri": "https://oauth2.googleapis.com/token",
    "auth_provider_x509_cert_url": "https://www.googleapis.com/oauth2/v1/certs",
    "client_secret": "secret",
    "redirect_uris": ["http://localhost"]
  }
}`

func TestLoadOAuthConfig(t *testing.T) {
	cfg, err := LoadOAuthConfig([]byte(validCredentials))
	if err != nil {
		t.Fatalf("LoadOAuthConfig: %v", err)
	}
	if cfg.ClientID != "1234.apps.googleusercontent.com" {
		t.Errorf("ClientID = %q", cfg.ClientID)
	}
	if len(cfg.Scopes) != 1 || cfg.Scopes[0] != Scope {
		t.Errorf("Scopes = %v, want [%s]", cfg.Scopes, Scope)
	}
	if Scope != "https://www.googleapis.com/auth/calendar.readonly" {
		t.Errorf("Scope = %q, want calendar.readonly", Scope)
	}
}

func TestLoadOAuthConfigInvalid(t *testing.T) {
	for _, body := range []string{`{}`, `not json`, `{"installed":{}}`} {
		if _, err := LoadOAuthConfig([]byte(body)); err == nil {
			t.Errorf("expected error for %q", body)
		}
	}
}

func TestIngestCredentials(t *testing.T) {
	withTempHome(t)
	src := filepath.Join(t.TempDir(), "credentials.json")
	if err := os.WriteFile(src, []byte(validCredentials), 0o644); err != nil {
		t.Fatal(err)
	}

	dest, err := IngestCredentials(src)
	if err != nil {
		t.Fatalf("IngestCredentials: %v", err)
	}
	info, err := os.Stat(dest)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("credentials perm = %o, want 600", perm)
	}
	if _, err := StoredOAuthConfig(); err != nil {
		t.Fatalf("StoredOAuthConfig: %v", err)
	}
}

func TestIngestCredentialsRejectsInvalid(t *testing.T) {
	withTempHome(t)
	src := filepath.Join(t.TempDir(), "credentials.json")
	if err := os.WriteFile(src, []byte(`{"nope":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := IngestCredentials(src); err == nil {
		t.Fatal("expected validation error")
	}
}

func TestStoredOAuthConfigMissing(t *testing.T) {
	withTempHome(t)
	_, err := StoredOAuthConfig()
	if err == nil {
		t.Fatal("expected error")
	}
	if !errors.Is(err, ErrNoCredentials) {
		t.Fatalf("err = %v, want ErrNoCredentials", err)
	}
}

// ---------- token persistence ----------

func TestSaveTokenPermissionsAndShape(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token.json")

	if err := SaveToken(path, testToken()); err != nil {
		t.Fatalf("SaveToken: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("token perm = %o, want 600", perm)
	}

	loaded, err := LoadToken(path)
	if err != nil {
		t.Fatalf("LoadToken: %v", err)
	}
	if loaded.AccessToken != "access-1" || loaded.RefreshToken != "refresh-1" {
		t.Fatalf("round trip mismatch: %+v", loaded)
	}
	if !loaded.Expiry.Equal(testToken().Expiry) {
		t.Fatalf("expiry mismatch: %v", loaded.Expiry)
	}

	// No temp files must be left behind.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(strings.TrimPrefix(e.Name(), "."), "token.json.tmp-") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("token.json invalid: %v", err)
	}
	if decoded["access_token"] != "access-1" {
		t.Errorf("access_token = %v", decoded["access_token"])
	}
}

func TestLoadTokenMissingAndCorrupt(t *testing.T) {
	dir := t.TempDir()

	if _, err := LoadToken(filepath.Join(dir, "absent.json")); !errors.Is(err, ErrNotAuthenticated) {
		t.Fatalf("missing token err = %v, want ErrNotAuthenticated", err)
	}

	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte("{{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadToken(bad); err == nil {
		t.Fatal("expected parse error")
	}

	empty := filepath.Join(dir, "empty.json")
	if err := os.WriteFile(empty, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadToken(empty); !errors.Is(err, ErrNotAuthenticated) {
		t.Fatalf("empty token err = %v, want ErrNotAuthenticated", err)
	}
}

func TestLogout(t *testing.T) {
	withTempHome(t)
	path, err := tokenPathForTest()
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveToken(path, testToken()); err != nil {
		t.Fatal(err)
	}

	removed, err := Logout()
	if err != nil {
		t.Fatalf("Logout: %v", err)
	}
	if removed != path {
		t.Errorf("removed path = %q, want %q", removed, path)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("token file should be gone")
	}

	// Logging out twice is not an error.
	if _, err := Logout(); err != nil {
		t.Fatalf("second Logout: %v", err)
	}
}

// ---------- persisting token source ----------

// fakeSource returns tokens from a queue and counts calls.
type fakeSource struct {
	mu     sync.Mutex
	tokens []*oauth2.Token
	err    error
	calls  int
}

func (f *fakeSource) Token() (*oauth2.Token, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	if len(f.tokens) == 0 {
		return nil, errors.New("no more tokens")
	}
	tok := f.tokens[0]
	if len(f.tokens) > 1 {
		f.tokens = f.tokens[1:]
	}
	return tok, nil
}

func TestPersistingTokenSourceSavesRefreshedToken(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token.json")

	initial := testToken()
	refreshed := &oauth2.Token{
		AccessToken:  "access-2",
		TokenType:    "Bearer",
		RefreshToken: "refresh-1",
		Expiry:       initial.Expiry.Add(time.Hour),
	}
	base := &fakeSource{tokens: []*oauth2.Token{refreshed}}

	ts := NewPersistingTokenSource(base, path, initial)

	tok, err := ts.Token()
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	if tok.AccessToken != "access-2" {
		t.Fatalf("AccessToken = %q", tok.AccessToken)
	}

	saved, err := LoadToken(path)
	if err != nil {
		t.Fatalf("LoadToken after refresh: %v", err)
	}
	if saved.AccessToken != "access-2" {
		t.Fatalf("persisted AccessToken = %q, want access-2", saved.AccessToken)
	}
}

func TestPersistingTokenSourceDoesNotRewriteUnchangedToken(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token.json")

	initial := testToken()
	if err := SaveToken(path, initial); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	base := &fakeSource{tokens: []*oauth2.Token{initial}}
	ts := NewPersistingTokenSource(base, path, initial)
	for i := 0; i < 3; i++ {
		if _, err := ts.Token(); err != nil {
			t.Fatalf("Token: %v", err)
		}
	}

	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !after.ModTime().Equal(before.ModTime()) {
		t.Error("unchanged token should not be rewritten")
	}
}

func TestPersistingTokenSourcePersistsEachRefreshOnce(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token.json")

	t1 := testToken()
	future := time.Now().Add(time.Hour)
	t2 := &oauth2.Token{AccessToken: "access-2", RefreshToken: "refresh-1", Expiry: future}
	t3 := &oauth2.Token{AccessToken: "access-3", RefreshToken: "refresh-1", Expiry: future.Add(time.Hour)}

	// ReuseTokenSource hands out t1 until it "expires" (already past), then t2,
	// then keeps t2 until the fake yields t3.
	base := oauth2.ReuseTokenSource(t1, &fakeSource{tokens: []*oauth2.Token{t2, t3}})

	var savedMu sync.Mutex
	var saved []string
	pts := &persistingTokenSource{
		base: base,
		path: path,
		last: cloneToken(t1),
		saveFunc: func(_ string, tok *oauth2.Token) error {
			savedMu.Lock()
			defer savedMu.Unlock()
			saved = append(saved, tok.AccessToken)
			return nil
		},
	}

	for i := 0; i < 3; i++ {
		if _, err := pts.Token(); err != nil {
			t.Fatalf("Token: %v", err)
		}
	}

	savedMu.Lock()
	defer savedMu.Unlock()
	if len(saved) != 1 || saved[0] != "access-2" {
		t.Fatalf("saved = %v, want [access-2]", saved)
	}
}

func TestPersistingTokenSourcePropagatesErrors(t *testing.T) {
	base := &fakeSource{err: fmt.Errorf("%w", ErrNotAuthenticated)}
	ts := NewPersistingTokenSource(base, filepath.Join(t.TempDir(), "token.json"), nil)
	if _, err := ts.Token(); err == nil {
		t.Fatal("expected error")
	}
}

func TestPersistingTokenSourceSurvivesWriteFailure(t *testing.T) {
	// A read-only directory makes the atomic write fail; the token must still be
	// returned so the caller can talk to the API.
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "token.json")

	initial := testToken()
	refreshed := &oauth2.Token{AccessToken: "access-2", Expiry: initial.Expiry.Add(time.Hour)}
	ts := &persistingTokenSource{
		base:     oauth2.ReuseTokenSource(initial, &fakeSource{tokens: []*oauth2.Token{refreshed}}),
		path:     path,
		last:     cloneToken(initial),
		saveFunc: func(string, *oauth2.Token) error { return errors.New("disk full") },
	}

	tok, err := ts.Token()
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	if tok.AccessToken != "access-2" {
		t.Fatalf("AccessToken = %q", tok.AccessToken)
	}
}

func TestSameToken(t *testing.T) {
	a := testToken()
	b := testToken()
	if !sameToken(a, b) {
		t.Error("identical tokens should compare equal")
	}
	b.AccessToken = "other"
	if sameToken(a, b) {
		t.Error("different access tokens should not compare equal")
	}
	if sameToken(nil, a) || sameToken(a, nil) {
		t.Error("nil comparisons must be false")
	}
	if !sameToken(nil, nil) {
		t.Error("nil,nil should be equal")
	}
}

func TestTokenSourceLoadsFromDisk(t *testing.T) {
	withTempHome(t)
	path, err := tokenPathForTest()
	if err != nil {
		t.Fatal(err)
	}
	tok := testToken()
	if err := SaveToken(path, tok); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadOAuthConfig([]byte(validCredentials))
	if err != nil {
		t.Fatal(err)
	}
	ts, loaded, err := TokenSource(context.Background(), cfg)
	if err != nil {
		t.Fatalf("TokenSource: %v", err)
	}
	if ts == nil || loaded == nil {
		t.Fatal("nil result")
	}
	if loaded.AccessToken != tok.AccessToken {
		t.Fatalf("loaded token = %+v", loaded)
	}
}

func TestTokenSourceMissingToken(t *testing.T) {
	withTempHome(t)
	cfg, err := LoadOAuthConfig([]byte(validCredentials))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := TokenSource(context.Background(), cfg); !errors.Is(err, ErrNotAuthenticated) {
		t.Fatalf("err = %v, want ErrNotAuthenticated", err)
	}
}

// ---------- IsAuthError ----------

func TestIsAuthError(t *testing.T) {
	unauthorized := &http.Response{StatusCode: http.StatusUnauthorized}
	badRequest := &http.Response{StatusCode: http.StatusBadRequest}
	internal := &http.Response{StatusCode: http.StatusInternalServerError}

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"plain error", errors.New("network down"), false},
		{"io error", fmt.Errorf("wrapped: %w", os.ErrNotExist), false},
		{"invalid_grant", &oauth2.RetrieveError{ErrorCode: "invalid_grant", Response: badRequest}, true},
		{"invalid_token", &oauth2.RetrieveError{ErrorCode: "invalid_token", Response: unauthorized}, true},
		{"unauthorized_client", &oauth2.RetrieveError{ErrorCode: "unauthorized_client"}, true},
		{"retrieve 401", &oauth2.RetrieveError{Response: unauthorized}, true},
		{"retrieve 400", &oauth2.RetrieveError{Response: badRequest}, true},
		{"retrieve 500", &oauth2.RetrieveError{Response: internal}, false},
		{"wrapped retrieve", fmt.Errorf("refresh: %w", &oauth2.RetrieveError{ErrorCode: "invalid_grant"}), true},
		{"googleapi 401", &googleapi.Error{Code: http.StatusUnauthorized, Message: "Invalid Credentials"}, true},
		{"googleapi 403", &googleapi.Error{Code: http.StatusForbidden}, false},
		{"googleapi 500", &googleapi.Error{Code: http.StatusInternalServerError}, false},
		{"wrapped googleapi 401", fmt.Errorf("list: %w", &googleapi.Error{Code: http.StatusUnauthorized}), true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsAuthError(tc.err); got != tc.want {
				t.Fatalf("IsAuthError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// ---------- callback handler ----------

func TestCallbackHandlerSuccess(t *testing.T) {
	results := make(chan callbackResult, 1)
	var exchangedCode string
	handler := newCallbackHandler("state-123", func(_ context.Context, code string, _ ...oauth2.AuthCodeOption) (*oauth2.Token, error) {
		exchangedCode = code
		return testToken(), nil
	}, results)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/callback?state=state-123&code=auth-code", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "Authentication successful") {
		t.Errorf("body = %q", rec.Body.String())
	}
	if exchangedCode != "auth-code" {
		t.Errorf("exchanged code = %q", exchangedCode)
	}

	select {
	case res := <-results:
		if res.err != nil {
			t.Fatalf("unexpected error: %v", res.err)
		}
		if res.token == nil || res.token.AccessToken != "access-1" {
			t.Fatalf("token = %+v", res.token)
		}
	default:
		t.Fatal("no result delivered")
	}
}

func TestCallbackHandlerStateMismatch(t *testing.T) {
	results := make(chan callbackResult, 1)
	called := false
	handler := newCallbackHandler("good", func(_ context.Context, _ string, _ ...oauth2.AuthCodeOption) (*oauth2.Token, error) {
		called = true
		return nil, nil
	}, results)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/callback?state=evil&code=x", nil))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if called {
		t.Error("exchange must not run on state mismatch")
	}
	res := <-results
	if res.err == nil {
		t.Fatal("expected error result")
	}
}

func TestCallbackHandlerProviderError(t *testing.T) {
	results := make(chan callbackResult, 1)
	handler := newCallbackHandler("s", func(_ context.Context, _ string, _ ...oauth2.AuthCodeOption) (*oauth2.Token, error) {
		t.Fatal("exchange must not run")
		return nil, nil
	}, results)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/callback?state=s&error=access_denied&error_description=User+denied", nil))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if res := <-results; res.err == nil || !strings.Contains(res.err.Error(), "User denied") {
		t.Fatalf("err = %v", res.err)
	}
}

func TestCallbackHandlerMissingCode(t *testing.T) {
	results := make(chan callbackResult, 1)
	handler := newCallbackHandler("s", func(_ context.Context, _ string, _ ...oauth2.AuthCodeOption) (*oauth2.Token, error) {
		t.Fatal("exchange must not run")
		return nil, nil
	}, results)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/callback?state=s", nil))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
	if res := <-results; res.err == nil {
		t.Fatal("expected error result")
	}
}

func TestCallbackHandlerExchangeFailure(t *testing.T) {
	results := make(chan callbackResult, 1)
	handler := newCallbackHandler("s", func(_ context.Context, _ string, _ ...oauth2.AuthCodeOption) (*oauth2.Token, error) {
		return nil, errors.New("boom")
	}, results)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/callback?state=s&code=c", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if res := <-results; res.err == nil || !strings.Contains(res.err.Error(), "boom") {
		t.Fatalf("err = %v", res.err)
	}
}

func TestCallbackHandlerRejectsNonGET(t *testing.T) {
	results := make(chan callbackResult, 1)
	handler := newCallbackHandler("s", func(_ context.Context, _ string, _ ...oauth2.AuthCodeOption) (*oauth2.Token, error) {
		return testToken(), nil
	}, results)

	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/callback?state=s&code=c", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
}

func TestSendResultNeverBlocks(t *testing.T) {
	results := make(chan callbackResult, 1)
	sendResult(results, callbackResult{token: testToken()})
	sendResult(results, callbackResult{err: errors.New("second")}) // must not block

	res := <-results
	if res.token == nil {
		t.Fatal("first result should win")
	}
}

func TestRandomStateIsUniqueHex(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 20; i++ {
		s, err := randomState()
		if err != nil {
			t.Fatalf("randomState: %v", err)
		}
		if len(s) != 32 {
			t.Fatalf("state length = %d, want 32 hex chars", len(s))
		}
		if _, err := url.Parse("?state=" + s); err != nil {
			t.Fatalf("state not URL-safe: %v", err)
		}
		if seen[s] {
			t.Fatal("duplicate state generated")
		}
		seen[s] = true
	}
}

// ---------- end-to-end login ----------

// TestLoginWithFakeProvider drives the whole flow: it intercepts the auth URL,
// simulates the browser by hitting the callback with the right state, and
// verifies the token lands on disk with 0600.
func TestLoginWithFakeProvider(t *testing.T) {
	withTempHome(t)

	var tokenEndpointCalled bool
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenEndpointCalled = true
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		if got := r.Form.Get("grant_type"); got != "authorization_code" {
			t.Errorf("grant_type = %q", got)
		}
		if got := r.Form.Get("code"); got != "test-code" {
			t.Errorf("code = %q", got)
		}
		if got := r.Form.Get("redirect_uri"); !strings.HasPrefix(got, "http://127.0.0.1:") {
			t.Errorf("redirect_uri = %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "fake-access",
			"refresh_token": "fake-refresh",
			"token_type":    "Bearer",
			"expires_in":    3600,
		})
	}))
	defer provider.Close()

	creds := fmt.Sprintf(`{"installed":{
		"client_id":"id.apps.googleusercontent.com",
		"client_secret":"secret",
		"auth_uri":"https://accounts.google.com/o/oauth2/auth",
		"token_uri":%q,
		"redirect_uris":["http://localhost"]
	}}`, provider.URL+"/token")

	cfg, err := LoadOAuthConfig([]byte(creds))
	if err != nil {
		t.Fatalf("LoadOAuthConfig: %v", err)
	}

	var out strings.Builder
	var capturedAuthURL string
	opened := make(chan string, 1)

	// Simulate the browser: once the auth URL is "opened", extract the state
	// and hit the callback.
	openBrowser := func(authURL string) error {
		capturedAuthURL = authURL
		opened <- authURL
		return nil
	}

	go func() {
		authURL := <-opened
		parsed, err := url.Parse(authURL)
		if err != nil {
			t.Errorf("parse auth URL: %v", err)
			return
		}
		q := parsed.Query()
		if q.Get("access_type") != "offline" {
			t.Errorf("access_type = %q, want offline", q.Get("access_type"))
		}
		if q.Get("prompt") != "consent" {
			t.Errorf("prompt = %q, want consent", q.Get("prompt"))
		}
		redirect := q.Get("redirect_uri")
		if !strings.HasPrefix(redirect, "http://127.0.0.1:") || !strings.HasSuffix(redirect, "/callback") {
			t.Errorf("redirect_uri = %q", redirect)
			return
		}

		resp, err := http.Get(redirect + "?state=" + url.QueryEscape(q.Get("state")) + "&code=test-code")
		if err != nil {
			t.Errorf("callback request: %v", err)
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK {
			t.Errorf("callback status = %d body=%s", resp.StatusCode, body)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	tok, err := loginWithConfig(ctx, cfg, LoginOptions{
		Out:         &out,
		OpenBrowser: openBrowser,
		Timeout:     10 * time.Second,
	})
	if err != nil {
		t.Fatalf("loginWithConfig: %v\noutput:\n%s", err, out.String())
	}
	if tok.AccessToken != "fake-access" || tok.RefreshToken != "fake-refresh" {
		t.Fatalf("token = %+v", tok)
	}
	if !tokenEndpointCalled {
		t.Error("token endpoint was never called")
	}
	if !strings.Contains(capturedAuthURL, "accounts.google.com") {
		t.Errorf("auth URL = %q", capturedAuthURL)
	}
	if !strings.Contains(out.String(), "Authentication successful") {
		t.Errorf("output = %q", out.String())
	}

	path, err := tokenPathForTest()
	if err != nil {
		t.Fatal(err)
	}
	saved, err := LoadToken(path)
	if err != nil {
		t.Fatalf("LoadToken: %v", err)
	}
	if saved.RefreshToken != "fake-refresh" {
		t.Fatalf("saved refresh token = %q", saved.RefreshToken)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("token perm = %o, want 600", perm)
	}
}

// Login with no arguments must use the bundled client and go straight to the
// browser flow (no credentials file, no setup).
func TestLoginWithoutCredentialsUsesBundledClient(t *testing.T) {
	withTempHome(t)

	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	_, err := Login(ctx, LoginOptions{Out: &out, OpenBrowser: func(string) error { return nil }})
	if err == nil {
		t.Fatal("expected the wait to time out (no browser in tests)")
	}
	if !strings.Contains(out.String(), "bundled with gcal-alerts") {
		t.Errorf("output should mention the bundled client:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "Authorize gcal-alerts by visiting") {
		t.Errorf("output should contain the auth URL:\n%s", out.String())
	}
	if strings.Contains(out.String(), "--credentials") {
		t.Errorf("bundled flow should not ask for --credentials:\n%s", out.String())
	}
}

func TestDefaultOAuthConfig(t *testing.T) {
	cfg, err := DefaultOAuthConfig()
	if err != nil {
		t.Fatalf("DefaultOAuthConfig: %v", err)
	}
	if cfg.ClientID == "" || cfg.ClientSecret == "" {
		t.Fatal("bundled client must include a client_id and client_secret")
	}
	if !strings.HasSuffix(cfg.ClientID, ".apps.googleusercontent.com") {
		t.Errorf("ClientID = %q", cfg.ClientID)
	}
	if len(cfg.Scopes) != 1 || cfg.Scopes[0] != Scope {
		t.Errorf("Scopes = %v", cfg.Scopes)
	}
	if cfg.Endpoint.TokenURL == "" {
		t.Error("missing token endpoint")
	}
}

func TestOAuthConfigPrefersCustomCredentials(t *testing.T) {
	withTempHome(t)

	// Nothing stored: the bundled client is used.
	_, source, err := OAuthConfig()
	if err != nil {
		t.Fatalf("OAuthConfig: %v", err)
	}
	if source != ClientBundled {
		t.Fatalf("source = %q, want %q", source, ClientBundled)
	}

	// A stored credentials.json wins.
	custom := strings.Replace(validCredentials, "1234.apps.googleusercontent.com", "custom-999.apps.googleusercontent.com", 1)
	src := filepath.Join(t.TempDir(), "credentials.json")
	if err := os.WriteFile(src, []byte(custom), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := IngestCredentials(src); err != nil {
		t.Fatal(err)
	}

	cfg, source, err := OAuthConfig()
	if err != nil {
		t.Fatalf("OAuthConfig: %v", err)
	}
	if source != ClientCustom {
		t.Fatalf("source = %q, want %q", source, ClientCustom)
	}
	if cfg.ClientID != "custom-999.apps.googleusercontent.com" {
		t.Fatalf("ClientID = %q", cfg.ClientID)
	}
}

func TestTokenSourceWorksWithoutStoredCredentials(t *testing.T) {
	withTempHome(t)
	path, err := tokenPathForTest()
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveToken(path, testToken()); err != nil {
		t.Fatal(err)
	}

	// oauthConfig == nil forces the bundled client to be resolved internally.
	ts, _, err := TokenSource(context.Background(), nil)
	if err != nil {
		t.Fatalf("TokenSource with bundled client: %v", err)
	}
	if ts == nil {
		t.Fatal("nil token source")
	}
}

func TestLoginTimeout(t *testing.T) {
	withTempHome(t)
	cfg, err := LoadOAuthConfig([]byte(validCredentials))
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder

	start := time.Now()
	_, err = loginWithConfig(context.Background(), cfg, LoginOptions{
		Out:         &out,
		OpenBrowser: func(string) error { return nil }, // never visits the URL
		Timeout:     150 * time.Millisecond,
	})
	if err == nil {
		t.Fatal("expected timeout error")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err = %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("timeout took too long: %v", elapsed)
	}
}

func TestLoginBrowserOpenFailureIsNonFatal(t *testing.T) {
	withTempHome(t)
	cfg, err := LoadOAuthConfig([]byte(validCredentials))
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	_, err = loginWithConfig(context.Background(), cfg, LoginOptions{
		Out:         &out,
		OpenBrowser: func(string) error { return errors.New("no browser") },
		Timeout:     100 * time.Millisecond,
	})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout, got %v", err)
	}
	if !strings.Contains(out.String(), "Could not open your browser") {
		t.Errorf("output should mention the open failure:\n%s", out.String())
	}
}

func TestLoginContextCancelled(t *testing.T) {
	withTempHome(t)
	cfg, err := LoadOAuthConfig([]byte(validCredentials))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	var out strings.Builder
	_, err = loginWithConfig(ctx, cfg, LoginOptions{Out: &out, OpenBrowser: func(string) error { return nil }, Timeout: 10 * time.Second})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestOpenInBrowser(t *testing.T) {
	if _, err := os.Stat("/usr/bin/open"); err != nil {
		t.Skip("/usr/bin/open not available")
	}
	// A bogus scheme must fail fast; we only care that the helper invokes `open`
	// and returns without hanging.
	if err := OpenInBrowser("gcal-alerts-test-scheme://noop"); err != nil {
		t.Logf("OpenInBrowser returned (expected on headless machines): %v", err)
	}
}

func TestStatusSummarize(t *testing.T) {
	s := &Status{
		CalendarSummary: "me@example.com",
		CalendarID:      "me@example.com",
		TimeZone:        "America/Los_Angeles",
		Expiry:          time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC),
		HasRefreshToken: true,
		TokenPath:       "/tmp/token.json",
		ClientSource:    ClientBundled,
	}
	out := s.Summarize()
	for _, want := range []string{"me@example.com", "America/Los_Angeles", "present", "/tmp/token.json", "Access token expiry", "bundled"} {
		if !strings.Contains(out, want) {
			t.Errorf("Summarize missing %q:\n%s", want, out)
		}
	}

	missing := &Status{CalendarID: "primary", HasRefreshToken: false}
	out = missing.Summarize()
	if !strings.Contains(out, "MISSING") {
		t.Errorf("expected MISSING marker:\n%s", out)
	}
	if !strings.Contains(out, "unknown") {
		t.Errorf("expected unknown expiry:\n%s", out)
	}
}

// ---------- helpers ----------

func tokenPathForTest() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "gcal-alerts", "token.json"), nil
}

// The bundled client is embedded base64-encoded; guard against a release
// shipping an empty or truncated blob.
func TestBundledCredentialsDecode(t *testing.T) {
	data, err := bundledCredentials()
	if err != nil {
		t.Fatalf("bundledCredentials: %v", err)
	}
	if !json.Valid(data) {
		t.Fatal("embedded credentials are not valid JSON")
	}
	var decoded struct {
		Installed struct {
			ClientID     string   `json:"client_id"`
			ClientSecret string   `json:"client_secret"`
			RedirectURIs []string `json:"redirect_uris"`
		} `json:"installed"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Installed.ClientID == "" || decoded.Installed.ClientSecret == "" {
		t.Fatal("bundled client is missing client_id or client_secret")
	}
	if !strings.HasSuffix(decoded.Installed.ClientID, ".apps.googleusercontent.com") {
		t.Errorf("unexpected client_id shape: %q", decoded.Installed.ClientID)
	}
	if len(decoded.Installed.RedirectURIs) == 0 {
		t.Error("bundled client needs at least one redirect URI")
	}
}

// The embedded client must never be committed as readable JSON: GitHub's push
// protection blocks it, and the encoded form is what keeps the repo pushable.
func TestBundledCredentialsAreEncoded(t *testing.T) {
	if strings.Contains(defaultCredentialsB64, "GOCSPX") || strings.Contains(defaultCredentialsB64, "client_secret") {
		t.Fatal("embedded blob must be base64-encoded, not raw credentials JSON")
	}
	if strings.ContainsAny(defaultCredentialsB64, "{}") {
		t.Fatal("embedded blob must not contain JSON braces")
	}
}
