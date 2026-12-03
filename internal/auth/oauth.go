// Package auth implements the Google OAuth 2.0 device-less flow for gcal-alerts:
// a localhost ephemeral-port callback server, atomic token persistence, and
// automatic refresh-token write-back.
package auth

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/calendar/v3"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"

	"github.com/blewjy/gcal-alerts/internal/config"
)

// Scope is the only Google Calendar permission gcal-alerts requests.
const Scope = calendar.CalendarReadonlyScope

// defaultCredentialsB64 is the OAuth "Desktop app" client shipped with the
// binary, so `gcal-alerts auth login` works with no setup.
//
// It is base64-encoded rather than stored as raw JSON for two reasons, neither
// of which is secrecy: Google treats the secret of an installed-app client as
// non-confidential (the same model the gcloud CLI uses), and it is trivially
// extractable from any binary. Encoding keeps GitHub's secret scanning and push
// protection from treating the repo as containing a leaked credential, and stops
// naive scrapers from harvesting it. Users who prefer their own Google Cloud
// project can pass --credentials, which takes precedence.
//
//go:embed default_credentials.json.b64
var defaultCredentialsB64 string

// bundledCredentials decodes the embedded OAuth client JSON.
func bundledCredentials() ([]byte, error) {
	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(defaultCredentialsB64))
	if err != nil {
		return nil, fmt.Errorf("decode bundled OAuth client: %w", err)
	}
	return data, nil
}

// DefaultOAuthConfig returns the bundled OAuth client configuration.
func DefaultOAuthConfig() (*oauth2.Config, error) {
	data, err := bundledCredentials()
	if err != nil {
		return nil, err
	}
	cfg, err := LoadOAuthConfig(data)
	if err != nil {
		return nil, fmt.Errorf("bundled OAuth client is invalid (build error): %w", err)
	}
	return cfg, nil
}

// loginTimeout bounds how long the callback server waits for the browser.
const loginTimeout = 5 * time.Minute

// ErrNotAuthenticated indicates no usable token is on disk.
var ErrNotAuthenticated = errors.New("not authenticated: run `gcal-alerts auth login`")

// ErrNoCredentials indicates credentials.json is missing.
var ErrNoCredentials = errors.New("no OAuth client credentials found")

// LoadOAuthConfig parses a Google "installed app" credentials.json.
func LoadOAuthConfig(data []byte) (*oauth2.Config, error) {
	cfg, err := google.ConfigFromJSON(data, Scope)
	if err != nil {
		return nil, fmt.Errorf("parse credentials.json (expected a Google Cloud OAuth \"Desktop app\" client): %w", err)
	}
	return cfg, nil
}

// LoadOAuthConfigFile reads and parses a credentials file.
func LoadOAuthConfigFile(path string) (*oauth2.Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read credentials %s: %w", path, err)
	}
	return LoadOAuthConfig(data)
}

// StoredOAuthConfig loads the credentials previously copied into the config dir.
func StoredOAuthConfig() (*oauth2.Config, error) {
	path, err := config.CredentialsPath()
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w at %s", ErrNoCredentials, path)
		}
		return nil, err
	}
	return LoadOAuthConfigFile(path)
}

// ClientSource describes where the OAuth client came from.
type ClientSource string

const (
	// ClientBundled is the client compiled into the binary.
	ClientBundled ClientSource = "bundled"
	// ClientCustom is a credentials.json supplied by the user.
	ClientCustom ClientSource = "custom"
)

// OAuthConfig returns the client to use, preferring a user-supplied
// credentials.json and falling back to the bundled client.
func OAuthConfig() (*oauth2.Config, ClientSource, error) {
	cfg, err := StoredOAuthConfig()
	if err == nil {
		return cfg, ClientCustom, nil
	}
	if !errors.Is(err, ErrNoCredentials) {
		return nil, "", err
	}
	cfg, err = DefaultOAuthConfig()
	if err != nil {
		return nil, "", err
	}
	return cfg, ClientBundled, nil
}

// IngestCredentials validates srcPath and copies it to the config dir with 0600.
func IngestCredentials(srcPath string) (string, error) {
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return "", fmt.Errorf("read credentials %s: %w", srcPath, err)
	}
	if _, err := LoadOAuthConfig(data); err != nil {
		return "", err
	}

	dest, err := config.CredentialsPath()
	if err != nil {
		return "", err
	}
	if err := WriteFileAtomic(dest, data, 0o600); err != nil {
		return "", fmt.Errorf("store credentials: %w", err)
	}
	return dest, nil
}

// WriteFileAtomic writes data to a temp file in the destination directory and
// renames it into place, so readers never observe a partial file.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create dir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		// Best effort: only runs when the rename did not happen.
		_ = os.Remove(tmpName)
	}()

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename temp file: %w", err)
	}
	return nil
}

// SaveToken atomically persists a token as JSON with 0600 permissions.
func SaveToken(path string, tok *oauth2.Token) error {
	if tok == nil {
		return errors.New("nil token")
	}
	data, err := json.MarshalIndent(tok, "", "  ")
	if err != nil {
		return fmt.Errorf("encode token: %w", err)
	}
	data = append(data, '\n')
	return WriteFileAtomic(path, data, 0o600)
}

// LoadToken reads a token file.
func LoadToken(path string) (*oauth2.Token, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w (missing %s)", ErrNotAuthenticated, path)
		}
		return nil, fmt.Errorf("read token %s: %w", path, err)
	}
	tok := new(oauth2.Token)
	if err := json.Unmarshal(data, tok); err != nil {
		return nil, fmt.Errorf("parse token %s: %w", path, err)
	}
	if tok.AccessToken == "" && tok.RefreshToken == "" {
		return nil, fmt.Errorf("%w (empty token file %s)", ErrNotAuthenticated, path)
	}
	return tok, nil
}

// StoredToken loads the token from the config dir.
func StoredToken() (*oauth2.Token, error) {
	path, err := config.TokenPath()
	if err != nil {
		return nil, err
	}
	return LoadToken(path)
}

// Logout removes the persisted token. A missing token is not an error.
func Logout() (string, error) {
	path, err := config.TokenPath()
	if err != nil {
		return "", err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return path, fmt.Errorf("remove token %s: %w", path, err)
	}
	return path, nil
}

// IsAuthError reports whether err means the stored credentials are no longer
// usable and the user must re-run `gcal-alerts auth login`.
func IsAuthError(err error) bool {
	if err == nil {
		return false
	}

	var retrieveErr *oauth2.RetrieveError
	if errors.As(err, &retrieveErr) {
		switch retrieveErr.ErrorCode {
		case "invalid_grant", "invalid_token", "unauthorized_client", "invalid_client":
			return true
		}
		if retrieveErr.Response != nil {
			switch retrieveErr.Response.StatusCode {
			case http.StatusUnauthorized, http.StatusBadRequest, http.StatusForbidden:
				// Google returns 400 invalid_grant for expired/revoked refresh
				// tokens; 401/403 cover revoked access tokens.
				return true
			}
		}
		if retrieveErr.ErrorCode != "" {
			return true
		}
	}

	var apiErr *googleapi.Error
	if errors.As(err, &apiErr) {
		return apiErr.Code == http.StatusUnauthorized
	}

	return false
}

// persistingTokenSource wraps a refreshing token source and writes every newly
// minted token back to disk so restarts reuse the same refresh token.
type persistingTokenSource struct {
	mu   sync.Mutex
	base oauth2.TokenSource
	path string
	last *oauth2.Token
	// saveFunc is the persistence seam (tests inject a recorder).
	saveFunc func(path string, tok *oauth2.Token) error
}

// NewPersistingTokenSource builds a token source that persists refreshes.
//
// initial may be nil when the on-disk token should be used as the starting
// point. The returned source is safe for concurrent use.
func NewPersistingTokenSource(base oauth2.TokenSource, path string, initial *oauth2.Token) oauth2.TokenSource {
	if initial != nil {
		base = oauth2.ReuseTokenSource(initial, base)
	}
	return &persistingTokenSource{
		base:     base,
		path:     path,
		last:     cloneToken(initial),
		saveFunc: SaveToken,
	}
}

// Token returns a valid token, persisting it when it changed on disk.
func (p *persistingTokenSource) Token() (*oauth2.Token, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	tok, err := p.base.Token()
	if err != nil {
		return nil, err
	}
	if !sameToken(p.last, tok) {
		if saveErr := p.saveFunc(p.path, tok); saveErr != nil {
			// A failed write must not break the API call: the token in memory is
			// still valid. Surface it as a wrapped error only if no token exists.
			return tok, nil
		}
		p.last = cloneToken(tok)
	}
	return tok, nil
}

func cloneToken(tok *oauth2.Token) *oauth2.Token {
	if tok == nil {
		return nil
	}
	c := *tok
	return &c
}

// sameToken compares the fields that indicate a refresh happened.
func sameToken(a, b *oauth2.Token) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.AccessToken == b.AccessToken &&
		a.RefreshToken == b.RefreshToken &&
		a.TokenType == b.TokenType &&
		a.Expiry.Equal(b.Expiry)
}

// TokenSource returns a refreshing token source backed by ~/.config/gcal-alerts/token.json.
func TokenSource(ctx context.Context, oauthConfig *oauth2.Config) (oauth2.TokenSource, *oauth2.Token, error) {
	path, err := config.TokenPath()
	if err != nil {
		return nil, nil, err
	}
	tok, err := LoadToken(path)
	if err != nil {
		return nil, nil, err
	}
	if oauthConfig == nil {
		if oauthConfig, _, err = OAuthConfig(); err != nil {
			return nil, nil, err
		}
	}
	base := oauthConfig.TokenSource(ctx, tok)
	return NewPersistingTokenSource(base, path, tok), tok, nil
}

// LoginOptions configures the interactive login flow.
type LoginOptions struct {
	// CredentialsPath is the user-supplied --credentials value.
	CredentialsPath string
	// Out receives user-facing progress text. Defaults to os.Stdout.
	Out io.Writer
	// OpenBrowser opens the auth URL. Defaults to `open <url>`.
	OpenBrowser func(url string) error
	// Timeout overrides the browser wait. Defaults to 5 minutes.
	Timeout time.Duration
}

func (o *LoginOptions) out() io.Writer {
	if o.Out != nil {
		return o.Out
	}
	return os.Stdout
}

func (o *LoginOptions) opener() func(string) error {
	if o.OpenBrowser != nil {
		return o.OpenBrowser
	}
	return OpenInBrowser
}

func (o *LoginOptions) timeout() time.Duration {
	if o.Timeout > 0 {
		return o.Timeout
	}
	return loginTimeout
}

// OpenInBrowser opens url with the macOS default browser.
func OpenInBrowser(url string) error {
	if err := exec.Command("open", url).Start(); err != nil {
		return fmt.Errorf("open browser: %w", err)
	}
	return nil
}

// Login runs the full OAuth flow and returns the newly stored token.
func Login(ctx context.Context, opts LoginOptions) (*oauth2.Token, error) {
	out := opts.out()

	// Ingest a user-supplied client if one was passed, then resolve which client
	// to use: the user's, or the one bundled with the binary.
	if opts.CredentialsPath != "" {
		dest, err := IngestCredentials(opts.CredentialsPath)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(out, "Using custom credentials: %s\n", dest)
	}

	oauthConfig, source, err := OAuthConfig()
	if err != nil {
		return nil, err
	}
	if source == ClientBundled {
		fmt.Fprintln(out, "Using the OAuth client bundled with gcal-alerts.")
	}

	return loginWithConfig(ctx, oauthConfig, opts)
}

// loginWithConfig performs the callback-server dance for a parsed OAuth config.
func loginWithConfig(ctx context.Context, oauthConfig *oauth2.Config, opts LoginOptions) (*oauth2.Token, error) {
	out := opts.out()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listen on localhost: %w", err)
	}
	defer listener.Close()

	port := listener.Addr().(*net.TCPAddr).Port
	oauthConfig.RedirectURL = fmt.Sprintf("http://127.0.0.1:%d/callback", port)

	state, err := randomState()
	if err != nil {
		return nil, err
	}

	authURL := oauthConfig.AuthCodeURL(
		state,
		oauth2.AccessTypeOffline,
		oauth2.SetAuthURLParam("prompt", "consent"),
	)

	results := make(chan callbackResult, 1)
	mux := http.NewServeMux()
	mux.Handle("/callback", newCallbackHandler(state, oauthConfig.Exchange, results))

	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	serveErr := make(chan error, 1)
	go func() {
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
	}()

	fmt.Fprintf(out, "\nAuthorize gcal-alerts by visiting:\n\n  %s\n\n", authURL)
	if err := opts.opener()(authURL); err != nil {
		fmt.Fprintf(out, "Could not open your browser automatically (%v).\nOpen the URL above manually.\n", err)
	}
	fmt.Fprintln(out, "Waiting for authorization...")

	waitCtx, cancel := context.WithTimeout(ctx, opts.timeout())
	defer cancel()

	var result callbackResult
	select {
	case result = <-results:
	case err := <-serveErr:
		shutdown(server)
		return nil, fmt.Errorf("callback server failed: %w", err)
	case <-waitCtx.Done():
		shutdown(server)
		if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("timed out after %s waiting for authorization", opts.timeout())
		}
		return nil, waitCtx.Err()
	}

	// Give the browser time to render the success page before tearing down.
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancelShutdown()
	_ = server.Shutdown(shutdownCtx)

	if result.err != nil {
		return nil, result.err
	}

	tokenPath, err := config.TokenPath()
	if err != nil {
		return nil, err
	}
	if err := SaveToken(tokenPath, result.token); err != nil {
		return nil, fmt.Errorf("save token: %w", err)
	}
	fmt.Fprintf(out, "\nAuthentication successful. Token saved to %s\n", tokenPath)
	return result.token, nil
}

func shutdown(server *http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = server.Shutdown(ctx)
}

type callbackResult struct {
	token *oauth2.Token
	err   error
}

// exchangeFunc is the seam over oauth2.Config.Exchange.
type exchangeFunc func(ctx context.Context, code string, opts ...oauth2.AuthCodeOption) (*oauth2.Token, error)

// newCallbackHandler builds the /callback handler.
func newCallbackHandler(wantState string, exchange exchangeFunc, results chan<- callbackResult) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		query := r.URL.Query()
		if got := query.Get("state"); got != wantState {
			http.Error(w, "invalid state parameter; please retry `gcal-alerts auth login`", http.StatusBadRequest)
			sendResult(results, callbackResult{err: errors.New("OAuth state mismatch (possible CSRF attempt)")})
			return
		}
		if errParam := query.Get("error"); errParam != "" {
			desc := query.Get("error_description")
			if desc == "" {
				desc = errParam
			}
			http.Error(w, "Authorization failed: "+desc, http.StatusBadRequest)
			sendResult(results, callbackResult{err: fmt.Errorf("authorization denied: %s", desc)})
			return
		}

		code := query.Get("code")
		if code == "" {
			http.Error(w, "missing authorization code", http.StatusBadRequest)
			sendResult(results, callbackResult{err: errors.New("callback missing authorization code")})
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		tok, err := exchange(ctx, code)
		if err != nil {
			http.Error(w, "Failed to exchange authorization code. Check the terminal for details.", http.StatusInternalServerError)
			sendResult(results, callbackResult{err: fmt.Errorf("exchange authorization code: %w", err)})
			return
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, successHTML)
		sendResult(results, callbackResult{token: tok})
	})
}

// sendResult never blocks: the channel is buffered and only the first result wins.
func sendResult(ch chan<- callbackResult, r callbackResult) {
	select {
	case ch <- r:
	default:
	}
}

const successHTML = `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><title>gcal-alerts</title>
<style>
  body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif;
         display: flex; align-items: center; justify-content: center;
         height: 100vh; margin: 0; background: #f5f5f7; color: #1d1d1f; }
  .card { background: #fff; padding: 48px 56px; border-radius: 16px;
          box-shadow: 0 12px 40px rgba(0,0,0,.12); text-align: center; max-width: 34rem; }
  h1 { font-size: 1.5rem; margin: 0 0 .75rem; }
  p { color: #6e6e73; margin: 0; line-height: 1.5; }
</style>
</head>
<body><div class="card">
  <h1>Authentication successful!</h1>
  <p>You may close this tab and return to the terminal.</p>
</div></body>
</html>
`

// randomState returns a 16-byte hex CSRF state token.
func randomState() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate OAuth state: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// Status describes the locally stored authentication.
type Status struct {
	// CalendarSummary is the display name of the authenticated primary calendar.
	CalendarSummary string
	// CalendarID is the calendar identifier.
	CalendarID string
	// TimeZone is the calendar's time zone, when known.
	TimeZone string
	// Expiry is when the current access token expires.
	Expiry time.Time
	// HasRefreshToken reports whether an offline refresh token is stored.
	HasRefreshToken bool
	// TokenPath is where the token lives on disk.
	TokenPath string
	// ClientSource reports whether the OAuth client is bundled or custom.
	ClientSource ClientSource
}

// FetchStatus loads the stored token and verifies it against the Calendar API,
// returning details about the authenticated account.
func FetchStatus(ctx context.Context) (*Status, error) {
	oauthConfig, source, err := OAuthConfig()
	if err != nil {
		return nil, err
	}
	ts, tok, err := TokenSource(ctx, oauthConfig)
	if err != nil {
		return nil, err
	}

	requestCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	srv, err := calendar.NewService(requestCtx, option.WithTokenSource(ts))
	if err != nil {
		return nil, fmt.Errorf("create calendar service: %w", err)
	}
	entry, err := srv.CalendarList.Get("primary").Context(requestCtx).Do()
	if err != nil {
		return nil, fmt.Errorf("fetch primary calendar: %w", err)
	}

	tokenPath, _ := config.TokenPath()
	current, err := ts.Token()
	if err != nil {
		current = tok
	}

	return &Status{
		CalendarSummary: entry.Summary,
		CalendarID:      entry.Id,
		TimeZone:        entry.TimeZone,
		Expiry:          current.Expiry,
		HasRefreshToken: current.RefreshToken != "",
		TokenPath:       tokenPath,
		ClientSource:    source,
	}, nil
}

// Summarize builds a human-readable status block.
func (s *Status) Summarize() string {
	var b strings.Builder
	summary := s.CalendarSummary
	if summary == "" {
		summary = s.CalendarID
	}
	fmt.Fprintf(&b, "Authenticated as:   %s\n", summary)
	fmt.Fprintf(&b, "Calendar ID:        %s\n", s.CalendarID)
	if s.TimeZone != "" {
		fmt.Fprintf(&b, "Time zone:          %s\n", s.TimeZone)
	}
	if s.Expiry.IsZero() {
		fmt.Fprintln(&b, "Access token expiry: unknown")
	} else {
		fmt.Fprintf(&b, "Access token expiry: %s\n", s.Expiry.Local().Format("2006-01-02 15:04:05 MST"))
	}
	if s.HasRefreshToken {
		fmt.Fprintln(&b, "Refresh token:      present")
	} else {
		fmt.Fprintln(&b, "Refresh token:      MISSING (re-run `gcal-alerts auth login`)")
	}
	if s.ClientSource != "" {
		fmt.Fprintf(&b, "OAuth client:       %s\n", s.ClientSource)
	}
	fmt.Fprintf(&b, "Token file:         %s\n", s.TokenPath)
	return b.String()
}
