// Command gcal-alerts notifies you a few minutes before Google Calendar meetings
// start, using native macOS notifications with click-to-join support.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/blewjy/gcal-alerts/internal/auth"
	"github.com/blewjy/gcal-alerts/internal/calendar"
	"github.com/blewjy/gcal-alerts/internal/config"
	"github.com/blewjy/gcal-alerts/internal/daemon"
	"github.com/blewjy/gcal-alerts/internal/notify"
	"github.com/blewjy/gcal-alerts/internal/service"
)

// version is overridden at build time via -ldflags "-X main.version=...".
var version = "0.1.0"

const usageText = `gcal-alerts — native macOS meeting reminders for Google Calendar

USAGE
  gcal-alerts <command> [options]

COMMANDS
  auth login [--credentials <file>]   Authorize Google Calendar (read-only)
  auth status                         Show the authenticated account and token state
  auth logout                         Delete the stored token

  upcoming                            List the next 24h of meetings
  test-notify                         Fire a test notification

  run                                 Run the scheduler in the foreground
  service install                     Install the background LaunchAgent
  service uninstall                   Remove the background LaunchAgent
  service status                      Show whether the agent is loaded and running
  service logs [-f]                   Show (or follow) the log file

  version                             Print the version
  help                                Print this help

FILES
  ~/.config/gcal-alerts/credentials.json   OAuth client (Desktop app) credentials
  ~/.config/gcal-alerts/token.json         OAuth token (auto-refreshed)
  ~/.config/gcal-alerts/config.json        Optional settings
  ~/.config/gcal-alerts/state.json         Deduplication ledger
  ~/Library/Logs/gcal-alerts.log           Background agent logs

EXAMPLES
  gcal-alerts auth login --credentials ~/Downloads/client_secret.json
  gcal-alerts test-notify
  gcal-alerts upcoming
  gcal-alerts service install
`

func main() {
	log.SetFlags(log.LstdFlags)
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run dispatches a command and returns the process exit code.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stdout, usageText)
		return 0
	}

	cmd := args[0]
	rest := args[1:]

	switch cmd {
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usageText)
		return 0
	case "version", "-v", "--version":
		fmt.Fprintf(stdout, "gcal-alerts %s\n", version)
		return 0
	case "auth":
		return runAuth(rest, stdout, stderr)
	case "upcoming":
		return runUpcoming(rest, stdout, stderr)
	case "test-notify":
		return runTestNotify(rest, stdout, stderr)
	case "run":
		return runDaemon(rest, stdout, stderr)
	case "service":
		return runService(rest, stdout, stderr)
	default:
		fmt.Fprintf(stderr, "gcal-alerts: unknown command %q\n\n", cmd)
		fmt.Fprint(stderr, usageText)
		return 2
	}
}

// ---------------------------------------------------------------------------
// auth
// ---------------------------------------------------------------------------

func runAuth(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, "usage: gcal-alerts auth <login|status|logout>\n")
		return 2
	}
	switch args[0] {
	case "login":
		return runAuthLogin(args[1:], stdout, stderr)
	case "status":
		return runAuthStatus(args[1:], stdout, stderr)
	case "logout":
		return runAuthLogout(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		fmt.Fprint(stdout, "usage: gcal-alerts auth <login|status|logout>\n")
		return 0
	default:
		fmt.Fprintf(stderr, "gcal-alerts auth: unknown subcommand %q\n", args[0])
		return 2
	}
}

func runAuthLogin(args []string, stdout, stderr io.Writer) int {
	credentialsPath, err := parseCredentialsFlag(args)
	if err != nil {
		fmt.Fprintf(stderr, "gcal-alerts auth login: %v\n", err)
		fmt.Fprint(stderr, "usage: gcal-alerts auth login [--credentials <path>]\n")
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if _, err := auth.Login(ctx, auth.LoginOptions{
		CredentialsPath: credentialsPath,
		Out:             stdout,
	}); err != nil {
		if errors.Is(err, context.Canceled) {
			fmt.Fprintln(stderr, "Login cancelled.")
			return 130
		}
		fmt.Fprintf(stderr, "Login failed: %v\n", err)
		return 1
	}
	return 0
}

// parseCredentialsFlag accepts "--credentials <path>" and "--credentials=<path>".
func parseCredentialsFlag(args []string) (string, error) {
	var path string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--credentials" || arg == "-credentials":
			if i+1 >= len(args) {
				return "", errors.New("--credentials requires a path")
			}
			path = args[i+1]
			i++
		case strings.HasPrefix(arg, "--credentials="):
			path = strings.TrimPrefix(arg, "--credentials=")
		case strings.HasPrefix(arg, "-credentials="):
			path = strings.TrimPrefix(arg, "-credentials=")
		case arg == "-h" || arg == "--help":
			return "", errors.New("usage: gcal-alerts auth login [--credentials <path>]")
		default:
			// Treat a bare path as the credentials file for convenience.
			if path == "" && !strings.HasPrefix(arg, "-") {
				path = arg
				continue
			}
			return "", fmt.Errorf("unexpected argument %q", arg)
		}
	}
	if path != "" {
		if _, err := os.Stat(path); err != nil {
			return "", fmt.Errorf("cannot read %s: %w", path, err)
		}
	}
	return path, nil
}

func runAuthStatus(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		fmt.Fprintln(stderr, "usage: gcal-alerts auth status")
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()

	status, err := auth.FetchStatus(ctx)
	if err != nil {
		if errors.Is(err, auth.ErrNotAuthenticated) || errors.Is(err, auth.ErrNoCredentials) {
			fmt.Fprintf(stderr, "Not authenticated: %v\n", err)
			return 1
		}
		fmt.Fprintf(stderr, "Status check failed: %v\n", err)
		if auth.IsAuthError(err) {
			fmt.Fprintln(stderr, "Run `gcal-alerts auth login` to reconnect Google Calendar.")
		}
		return 1
	}

	fmt.Fprint(stdout, status.Summarize())
	return 0
}

func runAuthLogout(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		fmt.Fprintln(stderr, "usage: gcal-alerts auth logout")
		return 2
	}
	path, err := auth.Logout()
	if err != nil {
		fmt.Fprintf(stderr, "Logout failed: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "Logged out. Removed %s\n", path)
	return 0
}

// ---------------------------------------------------------------------------
// upcoming
// ---------------------------------------------------------------------------

func runUpcoming(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "-h", "--help":
			fmt.Fprintln(stdout, "usage: gcal-alerts upcoming")
			return 0
		}
		fmt.Fprintln(stderr, "usage: gcal-alerts upcoming")
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(stderr, "Could not load config: %v\n", err)
		return 1
	}

	client, err := newCalendarClient(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}

	events, err := client.FetchUpcoming(ctx, cfg.CalendarID)
	if err != nil {
		fmt.Fprintf(stderr, "Could not fetch events: %v\n", err)
		if auth.IsAuthError(err) {
			fmt.Fprintln(stderr, "Run `gcal-alerts auth login` to reconnect Google Calendar.")
		}
		return 1
	}

	now := time.Now()
	pending := make([]calendar.Event, 0, len(events))
	for _, ev := range events {
		if ev.End.Before(now) {
			continue
		}
		pending = append(pending, ev)
	}
	sort.SliceStable(pending, func(i, j int) bool { return pending[i].Start.Before(pending[j].Start) })

	if len(pending) == 0 {
		fmt.Fprintf(stdout, "No meetings with notifications enabled in the next 24 hours (calendar: %s).\n", cfg.CalendarID)
		return 0
	}

	printEventTable(stdout, pending, now)
	return 0
}

// printEventTable renders a fixed-width table of upcoming meetings.
func printEventTable(w io.Writer, events []calendar.Event, now time.Time) {
	titleWidth := len("EVENT")
	for _, ev := range events {
		if n := len(truncate(ev.Title, 48)); n > titleWidth {
			titleWidth = n
		}
	}

	fmt.Fprintf(w, "%-19s  %-12s  %-*s  %s\n", "START", "IN", titleWidth, "EVENT", "JOIN")
	fmt.Fprintf(w, "%-19s  %-12s  %-*s  %s\n",
		strings.Repeat("-", 19), strings.Repeat("-", 12), titleWidth, strings.Repeat("-", titleWidth), strings.Repeat("-", 4))

	for _, ev := range events {
		link := ev.MeetingURL
		if link == "" {
			link = ev.HtmlLink
		}
		fmt.Fprintf(w, "%-19s  %-12s  %-*s  %s\n",
			ev.Start.Local().Format("Mon Jan 2 3:04 PM"),
			humanizeUntil(now, ev.Start, ev.End),
			titleWidth,
			truncate(ev.Title, 48),
			link,
		)
	}
}

// humanizeUntil renders "in 42m", "starting now", or "started 2m ago".
func humanizeUntil(now, start, end time.Time) string {
	d := start.Sub(now)
	switch {
	case d > time.Minute:
		return "in " + humanizeDuration(d)
	case d > -time.Minute:
		if now.Before(end) {
			return "starting now"
		}
		return "ended"
	case now.Before(end):
		return "started " + humanizeDuration(-d) + " ago"
	default:
		return "ended"
	}
}

// humanizeDuration renders a duration at minute granularity ("1h 05m", "42m").
func humanizeDuration(d time.Duration) string {
	if d < time.Minute {
		return "<1m"
	}
	d = d.Round(time.Minute)
	hours := int(d / time.Hour)
	minutes := int((d % time.Hour) / time.Minute)
	if hours > 0 {
		return fmt.Sprintf("%dh %02dm", hours, minutes)
	}
	return fmt.Sprintf("%dm", minutes)
}

func truncate(s string, max int) string {
	if max <= 1 || len(s) <= max {
		return s
	}
	return s[:max-1] + "…"
}

// ---------------------------------------------------------------------------
// test-notify
// ---------------------------------------------------------------------------

func runTestNotify(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "-h", "--help":
			fmt.Fprintln(stdout, "usage: gcal-alerts test-notify")
			return 0
		}
		fmt.Fprintln(stderr, "usage: gcal-alerts test-notify")
		return 2
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(stderr, "Could not load config: %v\n", err)
		return 1
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	n := notify.Notification{
		Title:    "gcal-alerts Test Meeting",
		Subtitle: "Starting now",
		Message:  "Click this notification to verify URL opening works",
		OpenURL:  "https://calendar.google.com",
		Sound:    cfg.Sound,
		GroupID:  "gcal-alerts-test",
	}

	notifier := notify.New()
	if err := notifier.Notify(ctx, n); err != nil {
		fmt.Fprintf(stderr, "Notification failed: %v\n", err)
		fmt.Fprintln(stderr, "Install terminal-notifier with: brew install terminal-notifier")
		return 1
	}

	fmt.Fprintln(stdout, "Test notification sent.")
	if driver := notifierDriver(notifier); driver == notify.DriverTerminalNotifier {
		if path, ok := notify.FindTerminalNotifier(); ok {
			fmt.Fprintf(stdout, "Driver: terminal-notifier (%s)\n", path)
		} else {
			fmt.Fprintln(stdout, "Driver: terminal-notifier")
		}
	} else {
		fmt.Fprintln(stdout, "Driver: /usr/bin/osascript (terminal-notifier unavailable)")
		fmt.Fprintln(stdout, "Hint: install terminal-notifier with `brew install terminal-notifier` and allow it in System Settings > Notifications.")
	}
	fmt.Fprintf(stdout, "Sound:  %s\n", cfg.Sound)
	fmt.Fprintln(stdout, "If nothing appeared, check System Settings > Notifications > terminal-notifier")
	fmt.Fprintln(stdout, "and set Alert style to Persistent (older macOS: Alerts).")
	fmt.Fprintln(stdout, "Click the notification to open https://calendar.google.com")
	return 0
}

// notifierDriver reports which notification driver actually delivered.
func notifierDriver(n notify.Notifier) string {
	if c, ok := n.(*notify.CompositeNotifier); ok {
		if driver := c.Driver(); driver != "" {
			return driver
		}
	}
	return notify.DriverOsascript
}

// ---------------------------------------------------------------------------
// run
// ---------------------------------------------------------------------------

func runDaemon(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "-h", "--help":
			fmt.Fprintln(stdout, "usage: gcal-alerts run")
			return 0
		}
		fmt.Fprintln(stderr, "usage: gcal-alerts run")
		return 2
	}

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintf(stderr, "Could not load config: %v\n", err)
		return 1
	}

	statePath, err := config.StatePath()
	if err != nil {
		fmt.Fprintf(stderr, "Could not resolve state path: %v\n", err)
		return 1
	}
	state, err := daemon.LoadState(statePath)
	if err != nil {
		fmt.Fprintf(stderr, "Could not load state: %v\n", err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	client, err := newCalendarClient(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "%v\n", err)
		return 1
	}

	logger := log.New(stdout, "", log.LstdFlags)

	d, err := daemon.New(daemon.Options{
		Config: daemon.Config{
			CalendarID:      cfg.CalendarID,
			ReminderMinutes: cfg.ReminderMinutes,
			PollInterval:    time.Duration(cfg.PollIntervalSeconds) * time.Second,
			TickInterval:    time.Duration(cfg.TickIntervalSeconds) * time.Second,
			GraceWindow:     time.Duration(cfg.GraceWindowMinutes) * time.Minute,
			Sound:           cfg.Sound,
		},
		Fetcher:  client,
		Notifier: notify.New(),
		State:    state,
		Logf:     logger.Printf,
	})
	if err != nil {
		fmt.Fprintf(stderr, "Could not start daemon: %v\n", err)
		return 1
	}

	fmt.Fprintf(stdout, "gcal-alerts %s running (%s)\n", version, daemon.Describe(d.Config()))
	fmt.Fprintln(stdout, "Press Ctrl-C to stop.")

	if err := d.Run(ctx); err != nil {
		fmt.Fprintf(stderr, "Daemon exited with error: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, "Stopped.")
	return 0
}

// ---------------------------------------------------------------------------
// service
// ---------------------------------------------------------------------------

func runService(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, "usage: gcal-alerts service <install|uninstall|status|logs>\n")
		return 2
	}

	mgr, err := service.NewManager()
	if err != nil {
		fmt.Fprintf(stderr, "Could not initialize service manager: %v\n", err)
		return 1
	}
	mgr.Out = stdout

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	switch args[0] {
	case "install":
		if err := mgr.Install(ctx); err != nil {
			fmt.Fprintf(stderr, "Install failed: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "Verify with: gcal-alerts service status && gcal-alerts service logs\n")
		return 0

	case "uninstall":
		if err := mgr.Uninstall(ctx); err != nil {
			fmt.Fprintf(stderr, "Uninstall failed: %v\n", err)
			return 1
		}
		return 0

	case "status":
		st, err := mgr.Status(ctx)
		if err != nil {
			fmt.Fprintf(stderr, "Status failed: %v\n", err)
			return 1
		}
		fmt.Fprint(stdout, st.Summary())
		if !st.Installed {
			fmt.Fprintln(stdout, "Run `gcal-alerts service install` to install the background agent.")
		}
		return 0

	case "logs":
		follow := false
		for _, arg := range args[1:] {
			switch arg {
			case "-f", "--follow":
				follow = true
			case "-h", "--help":
				fmt.Fprintln(stdout, "usage: gcal-alerts service logs [-f]")
				return 0
			default:
				fmt.Fprintf(stderr, "gcal-alerts service logs: unexpected argument %q\n", arg)
				return 2
			}
		}
		if follow {
			followCtx, followCancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer followCancel()
			if err := mgr.Logs(followCtx, true, stdout); err != nil {
				fmt.Fprintf(stderr, "Could not follow logs: %v\n", err)
				return 1
			}
			return 0
		}
		if err := mgr.Logs(context.Background(), false, stdout); err != nil {
			fmt.Fprintf(stderr, "%v\n", err)
			return 1
		}
		return 0

	case "help", "-h", "--help":
		fmt.Fprintln(stdout, "usage: gcal-alerts service <install|uninstall|status|logs [-f]>")
		return 0

	default:
		fmt.Fprintf(stderr, "gcal-alerts service: unknown subcommand %q\n", args[0])
		return 2
	}
}

// ---------------------------------------------------------------------------
// shared
// ---------------------------------------------------------------------------

// newCalendarClient builds an authenticated API client from the stored token.
func newCalendarClient(ctx context.Context) (*calendar.Client, error) {
	oauthConfig, _, err := auth.OAuthConfig()
	if err != nil {
		return nil, err
	}
	ts, _, err := auth.TokenSource(ctx, oauthConfig)
	if err != nil {
		if errors.Is(err, auth.ErrNotAuthenticated) {
			return nil, fmt.Errorf("not authenticated: %v", err)
		}
		return nil, err
	}
	client, err := calendar.NewClient(ctx, ts)
	if err != nil {
		return nil, err
	}
	return client, nil
}
