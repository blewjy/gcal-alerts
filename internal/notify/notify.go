// Package notify delivers native macOS notifications with a click-to-open URL.
//
// The primary driver is terminal-notifier (installed via Homebrew), which
// supports -open <URL>, sounds and notification grouping. When it is missing or
// fails, a CompositeNotifier falls back to /usr/bin/osascript so the user is
// never left without a notification.
package notify

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// Notification is a single native macOS notification.
type Notification struct {
	Title    string
	Subtitle string
	Message  string
	OpenURL  string
	Sound    string
	GroupID  string
}

// Notifier delivers a Notification.
type Notifier interface {
	Notify(ctx context.Context, n Notification) error
}

// Runner executes a command and returns its combined output. It is the seam
// that lets tests assert on the exact argv without spawning processes.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// ExecRunner runs the command for real.
func ExecRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	return cmd.CombinedOutput()
}

// terminalNotifierCandidates returns well-known install locations, used when
// PATH does not contain terminal-notifier.
//
// Two cases matter: launchd runs the agent with a minimal PATH (so the Homebrew
// prefixes are checked explicitly), and install.sh can drop a Homebrew-free copy
// under ~/.local/opt when brew is unavailable.
func terminalNotifierCandidates() []string {
	candidates := []string{
		"/opt/homebrew/bin/terminal-notifier",
		"/usr/local/bin/terminal-notifier",
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates,
			filepath.Join(home, ".local", "opt", "terminal-notifier",
				"terminal-notifier.app", "Contents", "MacOS", "terminal-notifier"))
	}
	return candidates
}

// OsascriptPath is the absolute path to the AppleScript interpreter.
const OsascriptPath = "/usr/bin/osascript"

// DefaultTimeout bounds a single driver invocation so a wedged helper process
// can never stall the scheduler or the fallback path.
const DefaultTimeout = 15 * time.Second

// Driver names reported by CompositeNotifier.Driver.
const (
	DriverTerminalNotifier = "terminal-notifier"
	DriverOsascript        = "osascript"
)

// ErrNotificationsDisabled means macOS has notifications turned off for
// terminal-notifier in System Settings.
var ErrNotificationsDisabled = errors.New("notifications are turned off for terminal-notifier")

// TerminalNotifier is the primary driver.
type TerminalNotifier struct {
	// BinaryPath overrides binary discovery when non-empty.
	BinaryPath string
	// Run executes the command; defaults to ExecRunner.
	Run Runner
	// Logf receives diagnostics; defaults to log.Printf.
	Logf func(format string, args ...any)
}

// FindTerminalNotifier resolves the terminal-notifier binary path.
//
// Order: PATH lookup, then the well-known install locations.
func FindTerminalNotifier() (string, bool) {
	return findTerminalNotifier(exec.LookPath, terminalNotifierCandidates())
}

// findTerminalNotifier is the testable core of FindTerminalNotifier.
func findTerminalNotifier(lookPath func(string) (string, error), candidates []string) (string, bool) {
	if p, err := lookPath("terminal-notifier"); err == nil && p != "" {
		return p, true
	}
	for _, candidate := range candidates {
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() {
			continue
		}
		if info.Mode().Perm()&0o111 != 0 {
			return candidate, true
		}
	}
	return "", false
}

// bin returns the binary to execute.
func (t *TerminalNotifier) bin() (string, bool) {
	if t.BinaryPath != "" {
		return t.BinaryPath, true
	}
	return FindTerminalNotifier()
}

func (t *TerminalNotifier) runner() Runner {
	if t.Run != nil {
		return t.Run
	}
	return ExecRunner
}

func (t *TerminalNotifier) logf() func(string, ...any) {
	if t.Logf != nil {
		return t.Logf
	}
	return log.Printf
}

// Args builds the terminal-notifier argv for n.
//
// Exported for tests and for `--print-args` style debugging.
func (t *TerminalNotifier) Args(n Notification) []string {
	args := []string{
		"-title", sanitize(n.Title),
		"-subtitle", sanitize(n.Subtitle),
		"-message", sanitize(n.Message),
	}
	if n.Sound != "" {
		args = append(args, "-sound", n.Sound)
	}
	if n.GroupID != "" {
		args = append(args, "-group", n.GroupID)
	}
	if n.OpenURL != "" {
		args = append(args, "-open", n.OpenURL)
	}
	return args
}

// Notify sends the notification through terminal-notifier.
func (t *TerminalNotifier) Notify(ctx context.Context, n Notification) error {
	bin, ok := t.bin()
	if !ok {
		return ErrTerminalNotifierMissing
	}

	callCtx, cancel := withTimeout(ctx, DefaultTimeout)
	defer cancel()

	out, err := t.runner()(callCtx, bin, t.Args(n)...)
	if err != nil {
		output := strings.TrimSpace(string(out))
		if strings.Contains(strings.ToLower(output), "notifications are turned off") {
			return fmt.Errorf("%w: allow it in System Settings > Notifications (or run: tccutil reset UserNotification fr.julienxx.oss.terminal-notifier)", ErrNotificationsDisabled)
		}
		return fmt.Errorf("terminal-notifier %s: %w (output: %s)", bin, err, output)
	}
	if len(out) > 0 {
		t.logf()("terminal-notifier output: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

// sanitize neutralises values that terminal-notifier would otherwise parse as
// option flags. A leading "[" or "-" is prefixed with a space so the value is
// treated as text.
func sanitize(s string) string {
	if s == "" {
		return s
	}
	if strings.HasPrefix(s, "[") || strings.HasPrefix(s, "-") {
		return " " + s
	}
	return s
}

// OsascriptNotifier is the fallback driver using AppleScript.
type OsascriptNotifier struct {
	// Run executes the command; defaults to ExecRunner.
	Run Runner
	// Logf receives diagnostics; defaults to log.Printf.
	Logf func(format string, args ...any)
}

func (o *OsascriptNotifier) runner() Runner {
	if o.Run != nil {
		return o.Run
	}
	return ExecRunner
}

func (o *OsascriptNotifier) logf() func(string, ...any) {
	if o.Logf != nil {
		return o.Logf
	}
	return log.Printf
}

// Script renders the AppleScript statement for n.
func (o *OsascriptNotifier) Script(n Notification) string {
	script := fmt.Sprintf("display notification %s with title %s", appleString(n.Message), appleString(n.Title))
	if n.Subtitle != "" {
		script += fmt.Sprintf(" subtitle %s", appleString(n.Subtitle))
	}
	if n.Sound != "" {
		script += fmt.Sprintf(" sound name %s", appleString(n.Sound))
	}
	return script
}

// Args builds the osascript argv for n.
func (o *OsascriptNotifier) Args(n Notification) []string {
	return []string{"-e", o.Script(n)}
}

// Notify sends the notification through osascript.
func (o *OsascriptNotifier) Notify(ctx context.Context, n Notification) error {
	callCtx, cancel := withTimeout(ctx, DefaultTimeout)
	defer cancel()

	out, err := o.runner()(callCtx, OsascriptPath, o.Args(n)...)
	if err != nil {
		return fmt.Errorf("osascript: %w (output: %s)", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// appleString quotes s as an AppleScript string literal, escaping backslashes
// and double quotes.
func appleString(s string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	return `"` + replacer.Replace(s) + `"`
}

// ErrTerminalNotifierMissing indicates the primary driver is unavailable.
var ErrTerminalNotifierMissing = errors.New("terminal-notifier not found")

// CompositeNotifier tries Primary, falling back to Fallback on any error.
type CompositeNotifier struct {
	Primary  Notifier
	Fallback Notifier
	// Logf receives the fallback warning; defaults to log.Printf.
	Logf func(format string, args ...any)

	mu     sync.Mutex
	driver string
}

// Driver reports which driver last delivered a notification successfully.
func (c *CompositeNotifier) Driver() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.driver
}

func (c *CompositeNotifier) setDriver(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.driver = name
}

func (c *CompositeNotifier) logf() func(string, ...any) {
	if c.Logf != nil {
		return c.Logf
	}
	return log.Printf
}

// Notify attempts the primary notifier and falls back on failure.
func (c *CompositeNotifier) Notify(ctx context.Context, n Notification) error {
	if c.Primary != nil {
		err := c.Primary.Notify(ctx, n)
		if err == nil {
			c.setDriver(DriverTerminalNotifier)
			return nil
		}
		if errors.Is(err, ErrNotificationsDisabled) {
			c.logf()("WARN: %v — falling back to osascript", err)
		} else {
			c.logf()("WARN: primary notifier failed (%v); falling back to osascript", err)
		}
	}
	if c.Fallback == nil {
		return fmt.Errorf("no working notification driver available")
	}
	if err := c.Fallback.Notify(ctx, n); err != nil {
		return err
	}
	c.setDriver(DriverOsascript)
	return nil
}

// New returns the production notifier stack: terminal-notifier with an
// osascript fallback.
func New() Notifier {
	return &CompositeNotifier{
		Primary:  &TerminalNotifier{},
		Fallback: &OsascriptNotifier{},
	}
}

// HostOf returns the host portion of a URL for user-facing copy
// (e.g. "meet.google.com"). It returns "" when the URL has no host.
func HostOf(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	trimmed := rawURL
	if i := strings.Index(trimmed, "://"); i >= 0 {
		trimmed = trimmed[i+3:]
	}
	if i := strings.IndexAny(trimmed, "/?#"); i >= 0 {
		trimmed = trimmed[:i]
	}
	trimmed = strings.TrimPrefix(trimmed, "www.")
	if host, _, found := strings.Cut(trimmed, "@"); found {
		trimmed = host
	}
	if i := strings.Index(trimmed, ":"); i >= 0 {
		trimmed = trimmed[:i]
	}
	return strings.ToLower(trimmed)
}

// withTimeout derives a context that expires no later than d, preserving an
// earlier caller deadline.
func withTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) <= d {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, d)
}

// IsWebURL reports whether s looks like an http(s) URL.
func IsWebURL(s string) bool {
	lower := strings.ToLower(s)
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}
