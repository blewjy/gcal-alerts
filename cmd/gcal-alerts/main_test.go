package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blewjy/gcal-alerts/internal/calendar"
	"github.com/blewjy/gcal-alerts/internal/notify"
)

func runCLI(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(args, &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestNoArgsPrintsUsage(t *testing.T) {
	code, stdout, _ := runCLI(t)
	if code != 0 {
		t.Fatalf("exit = %d", code)
	}
	if !strings.Contains(stdout, "USAGE") || !strings.Contains(stdout, "auth login") {
		t.Fatalf("usage output = %q", stdout)
	}
}

func TestHelp(t *testing.T) {
	for _, arg := range []string{"help", "-h", "--help"} {
		code, stdout, _ := runCLI(t, arg)
		if code != 0 {
			t.Errorf("%s exit = %d", arg, code)
		}
		for _, want := range []string{"upcoming", "test-notify", "service install", "credentials.json"} {
			if !strings.Contains(stdout, want) {
				t.Errorf("%s output missing %q", arg, want)
			}
		}
	}
}

func TestVersion(t *testing.T) {
	for _, arg := range []string{"version", "-v", "--version"} {
		code, stdout, _ := runCLI(t, arg)
		if code != 0 {
			t.Errorf("%s exit = %d", arg, code)
		}
		if !strings.HasPrefix(stdout, "gcal-alerts "+version) {
			t.Errorf("%s output = %q", arg, stdout)
		}
	}
}

func TestUnknownCommand(t *testing.T) {
	code, _, stderr := runCLI(t, "frobnicate")
	if code != 2 {
		t.Errorf("exit = %d, want 2", code)
	}
	if !strings.Contains(stderr, `unknown command "frobnicate"`) {
		t.Errorf("stderr = %q", stderr)
	}
}

func TestAuthUsageErrors(t *testing.T) {
	tests := [][]string{
		{"auth"},
		{"auth", "nope"},
		{"auth", "status", "extra"},
		{"auth", "logout", "extra"},
		{"upcoming", "extra"},
		{"test-notify", "extra"},
		{"run", "extra"},
		{"service"},
		{"service", "nope"},
	}
	for _, args := range tests {
		code, _, stderr := runCLI(t, args...)
		if code != 2 {
			t.Errorf("%v exit = %d, want 2 (stderr=%q)", args, code, stderr)
		}
		if stderr == "" {
			t.Errorf("%v should print a usage hint", args)
		}
	}
}

func TestAuthSubcommandHelp(t *testing.T) {
	code, stdout, _ := runCLI(t, "auth", "help")
	if code != 0 {
		t.Fatalf("exit = %d", code)
	}
	if !strings.Contains(stdout, "login") {
		t.Fatalf("output = %q", stdout)
	}
}

func TestParseCredentialsFlag(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "credentials.json")
	if err := os.WriteFile(existing, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		args    []string
		want    string
		wantErr bool
	}{
		{"none", nil, "", false},
		{"space form", []string{"--credentials", existing}, existing, false},
		{"equals form", []string{"--credentials=" + existing}, existing, false},
		{"single dash equals", []string{"-credentials=" + existing}, existing, false},
		{"bare path", []string{existing}, existing, false},
		{"missing value", []string{"--credentials"}, "", true},
		{"nonexistent file", []string{"--credentials", filepath.Join(dir, "nope.json")}, "", true},
		{"unknown flag", []string{"--bogus"}, "", true},
		{"extra positional", []string{existing, existing}, "", true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseCredentialsFlag(tc.args)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestParseCredentialsFlagHelp(t *testing.T) {
	if _, err := parseCredentialsFlag([]string{"--help"}); err == nil {
		t.Fatal("expected a usage error for --help")
	}
}

func TestHumanizeDuration(t *testing.T) {
	tests := []struct {
		in   time.Duration
		want string
	}{
		{30 * time.Second, "<1m"},
		{time.Minute, "1m"},
		{42 * time.Minute, "42m"},
		{90 * time.Minute, "1h 30m"},
		{2*time.Hour + 5*time.Minute, "2h 05m"},
	}
	for _, tc := range tests {
		if got := humanizeDuration(tc.in); got != tc.want {
			t.Errorf("humanizeDuration(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestHumanizeUntil(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.Local)
	tests := []struct {
		name  string
		start time.Time
		end   time.Time
		want  string
	}{
		{"future", now.Add(42 * time.Minute), now.Add(90 * time.Minute), "in 42m"},
		{"at start", now, now.Add(time.Hour), "starting now"},
		{"in progress", now.Add(-5 * time.Minute), now.Add(25 * time.Minute), "started 5m ago"},
		{"ended", now.Add(-2 * time.Hour), now.Add(-time.Hour), "ended"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := humanizeUntil(now, tc.start, tc.end); got != tc.want {
				t.Fatalf("humanizeUntil = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTruncate(t *testing.T) {
	if got := truncate("short", 10); got != "short" {
		t.Errorf("truncate short = %q", got)
	}
	if got := truncate("abcdefghij", 5); got != "abcd…" {
		t.Errorf("truncate = %q", got)
	}
	if got := truncate("abcdefghij", 1); got != "abcdefghij" {
		t.Errorf("max<=1 should not truncate, got %q", got)
	}
}

func TestPrintEventTable(t *testing.T) {
	now := time.Date(2026, 1, 2, 10, 0, 0, 0, time.Local)
	events := []calendar.Event{
		{
			ID:         "evt-1",
			Title:      "Standup",
			Start:      now.Add(5 * time.Minute),
			End:        now.Add(35 * time.Minute),
			MeetingURL: "https://meet.google.com/abc-defg-hij",
		},
		{
			ID:       "evt-2",
			Title:    "A very long meeting title that should be truncated for the table",
			Start:    now.Add(2 * time.Hour),
			End:      now.Add(3 * time.Hour),
			HtmlLink: "https://calendar.google.com/event?eid=2",
		},
	}

	var b strings.Builder
	printEventTable(&b, events, now)
	out := b.String()

	for _, want := range []string{"START", "IN", "EVENT", "JOIN", "Standup", "in 5m", "https://meet.google.com/abc-defg-hij"} {
		if !strings.Contains(out, want) {
			t.Errorf("table missing %q:\n%s", want, out)
		}
	}
	// The long title is truncated but the fallback link is still shown.
	if !strings.Contains(out, "…") {
		t.Errorf("expected truncation marker:\n%s", out)
	}
	if !strings.Contains(out, "https://calendar.google.com/event?eid=2") {
		t.Errorf("expected htmlLink fallback:\n%s", out)
	}
}

func TestServiceLogsRejectsUnknownFlag(t *testing.T) {
	code, _, stderr := runCLI(t, "service", "logs", "--bogus")
	if code != 2 {
		t.Fatalf("exit = %d, want 2", code)
	}
	if !strings.Contains(stderr, "unexpected argument") {
		t.Fatalf("stderr = %q", stderr)
	}
}

func TestServiceHelp(t *testing.T) {
	code, stdout, _ := runCLI(t, "service", "help")
	if code != 0 {
		t.Fatalf("exit = %d", code)
	}
	if !strings.Contains(stdout, "install") || !strings.Contains(stdout, "logs") {
		t.Fatalf("output = %q", stdout)
	}
}

func TestServiceLogsHelp(t *testing.T) {
	code, stdout, _ := runCLI(t, "service", "logs", "--help")
	if code != 0 {
		t.Fatalf("exit = %d", code)
	}
	if !strings.Contains(stdout, "-f") {
		t.Fatalf("output = %q", stdout)
	}
}

func TestNotifierDriverDefault(t *testing.T) {
	c := &notify.CompositeNotifier{}
	if got := notifierDriver(c); got != notify.DriverOsascript {
		t.Fatalf("notifierDriver = %q, want %q", got, notify.DriverOsascript)
	}
	if got := notifierDriver(&stubNotifier{}); got != notify.DriverOsascript {
		t.Fatalf("notifierDriver for a non-composite = %q", got)
	}
}

type stubNotifier struct{}

func (stubNotifier) Notify(context.Context, notify.Notification) error { return nil }
