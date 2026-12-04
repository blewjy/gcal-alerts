package notify

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// recordRunner captures invocations and replies with a canned result.
type recordRunner struct {
	calls  [][]string
	out    []byte
	err    error
	errOnN int // fail on the Nth call (1-based); 0 means never
}

func (r *recordRunner) run(_ context.Context, name string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, append([]string{name}, args...))
	if r.errOnN > 0 && len(r.calls) == r.errOnN {
		return r.out, r.err
	}
	if r.err != nil && r.errOnN == 0 {
		return r.out, r.err
	}
	return nil, nil
}

func quietLog(string, ...any) {}

func TestTerminalNotifierArgs(t *testing.T) {
	tn := &TerminalNotifier{BinaryPath: "/opt/homebrew/bin/terminal-notifier"}

	tests := []struct {
		name string
		in   Notification
		want []string
	}{
		{
			name: "full notification",
			in: Notification{
				Title:    "Standup",
				Subtitle: "Starting in 5 minutes (10:00 AM)",
				Message:  "Click to join meeting (meet.google.com)",
				OpenURL:  "https://meet.google.com/abc-defg-hij",
				Sound:    "Glass",
				GroupID:  "gcal-alerts-evt-1",
			},
			want: []string{
				"-title", "Standup",
				"-subtitle", "Starting in 5 minutes (10:00 AM)",
				"-message", "Click to join meeting (meet.google.com)",
				"-sound", "Glass",
				"-group", "gcal-alerts-evt-1",
				"-open", "https://meet.google.com/abc-defg-hij",
			},
		},
		{
			name: "no optional fields",
			in:   Notification{Title: "T", Subtitle: "S", Message: "M"},
			want: []string{"-title", "T", "-subtitle", "S", "-message", "M"},
		},
		{
			name: "leading bracket is escaped",
			in:   Notification{Title: "[WIP] Review", Subtitle: "s", Message: "[urgent] join"},
			want: []string{
				"-title", " [WIP] Review",
				"-subtitle", "s",
				"-message", " [urgent] join",
			},
		},
		{
			name: "leading dash is escaped",
			in:   Notification{Title: "-1:1 sync", Subtitle: "-soon", Message: "-message"},
			want: []string{
				"-title", " -1:1 sync",
				"-subtitle", " -soon",
				"-message", " -message",
			},
		},
		{
			name: "interior bracket untouched",
			in:   Notification{Title: "Sprint [3] planning", Subtitle: "", Message: "x"},
			want: []string{
				"-title", "Sprint [3] planning",
				"-subtitle", "",
				"-message", "x",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := tn.Args(tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Args() =\n  %q\nwant\n  %q", got, tc.want)
			}
		})
	}
}

func TestTerminalNotifierNotifyInvokesBinary(t *testing.T) {
	rr := &recordRunner{}
	tn := &TerminalNotifier{BinaryPath: "/custom/bin/terminal-notifier", Run: rr.run, Logf: quietLog}

	err := tn.Notify(context.Background(), Notification{Title: "Hi", Message: "there"})
	if err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if len(rr.calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(rr.calls))
	}
	call := rr.calls[0]
	if call[0] != "/custom/bin/terminal-notifier" {
		t.Errorf("binary = %q", call[0])
	}
	want := []string{"-title", "Hi", "-subtitle", "", "-message", "there"}
	if !reflect.DeepEqual(call[1:], want) {
		t.Errorf("args = %q, want %q", call[1:], want)
	}
}

func TestTerminalNotifierMissingReturnsError(t *testing.T) {
	tn := &TerminalNotifier{Run: (&recordRunner{}).run, Logf: quietLog}
	// Force discovery failure by pointing PATH somewhere empty and stubbing
	// the well-known candidates check via BinaryPath that does not exist is not
	// enough (we bypass lookup); instead exercise the lookup-failure branch.
	if _, found := FindTerminalNotifier(); !found {
		err := tn.Notify(context.Background(), Notification{Title: "x"})
		if !errors.Is(err, ErrTerminalNotifierMissing) {
			t.Fatalf("err = %v, want ErrTerminalNotifierMissing", err)
		}
	}
}

func TestTerminalNotifierErrorPropagates(t *testing.T) {
	rr := &recordRunner{out: []byte("boom"), err: errors.New("exit 1")}
	tn := &TerminalNotifier{BinaryPath: "/tn", Run: rr.run, Logf: quietLog}

	err := tn.Notify(context.Background(), Notification{Title: "x"})
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "boom") {
		t.Errorf("error should include command output, got %v", err)
	}
}

func TestFindTerminalNotifierUsesPATH(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "terminal-notifier")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)

	got, ok := FindTerminalNotifier()
	if !ok {
		t.Fatal("expected to find terminal-notifier on PATH")
	}
	if got != bin {
		t.Fatalf("found %q, want %q", got, bin)
	}
}

func TestFindTerminalNotifierFallsBackToHomebrewPaths(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no terminal-notifier here
	got, ok := FindTerminalNotifier()
	if !ok {
		t.Skip("no Homebrew terminal-notifier installed on this machine")
	}
	if !strings.Contains(got, "terminal-notifier") {
		t.Fatalf("unexpected path %q", got)
	}
}

func TestOsascriptScript(t *testing.T) {
	on := &OsascriptNotifier{}

	tests := []struct {
		name string
		in   Notification
		want string
	}{
		{
			name: "with subtitle and sound",
			in:   Notification{Title: "Standup", Subtitle: "Starting now", Message: "Click to join", Sound: "Glass"},
			want: `display notification "Click to join" with title "Standup" subtitle "Starting now" sound name "Glass"`,
		},
		{
			name: "without optional parts",
			in:   Notification{Title: "T", Message: "M"},
			want: `display notification "M" with title "T"`,
		},
		{
			name: "escapes quotes and backslashes",
			in:   Notification{Title: `say "hi"`, Message: `C:\temp`},
			want: `display notification "C:\\temp" with title "say \"hi\""`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := on.Script(tc.in); got != tc.want {
				t.Fatalf("Script() =\n  %s\nwant\n  %s", got, tc.want)
			}
		})
	}
}

func TestOsascriptNotifyArgs(t *testing.T) {
	rr := &recordRunner{}
	on := &OsascriptNotifier{Run: rr.run, Logf: quietLog}

	err := on.Notify(context.Background(), Notification{Title: "T", Subtitle: "S", Message: "M", Sound: "Glass"})
	if err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if len(rr.calls) != 1 {
		t.Fatalf("calls = %d", len(rr.calls))
	}
	call := rr.calls[0]
	if call[0] != "/usr/bin/osascript" {
		t.Errorf("binary = %q, want /usr/bin/osascript", call[0])
	}
	want := []string{"-e", `display notification "M" with title "T" subtitle "S" sound name "Glass"`}
	if !reflect.DeepEqual(call[1:], want) {
		t.Errorf("args = %q, want %q", call[1:], want)
	}
}

func TestOsascriptErrorPropagates(t *testing.T) {
	rr := &recordRunner{err: errors.New("nope")}
	on := &OsascriptNotifier{Run: rr.run, Logf: quietLog}
	if err := on.Notify(context.Background(), Notification{Title: "x"}); err == nil {
		t.Fatal("expected error")
	}
}

func TestCompositeFallsBackWhenPrimaryFails(t *testing.T) {
	var warned []string
	primaryRuns := &recordRunner{err: errors.New("terminal-notifier missing")}
	fallbackRuns := &recordRunner{}

	c := &CompositeNotifier{
		Primary:  &TerminalNotifier{BinaryPath: "/tn", Run: primaryRuns.run, Logf: quietLog},
		Fallback: &OsascriptNotifier{Run: fallbackRuns.run, Logf: quietLog},
		Logf:     func(f string, a ...any) { warned = append(warned, f) },
	}

	if err := c.Notify(context.Background(), Notification{Title: "T", Message: "M"}); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if len(primaryRuns.calls) != 1 {
		t.Errorf("primary calls = %d, want 1", len(primaryRuns.calls))
	}
	if len(fallbackRuns.calls) != 1 {
		t.Errorf("fallback calls = %d, want 1", len(fallbackRuns.calls))
	}
	if fallbackRuns.calls[0][0] != OsascriptPath {
		t.Errorf("fallback binary = %q", fallbackRuns.calls[0][0])
	}
	if len(warned) == 0 {
		t.Error("expected a logged warning about the fallback")
	}
}

func TestCompositeUsesPrimaryWhenItSucceeds(t *testing.T) {
	primaryRuns := &recordRunner{}
	fallbackRuns := &recordRunner{}

	c := &CompositeNotifier{
		Primary:  &TerminalNotifier{BinaryPath: "/tn", Run: primaryRuns.run, Logf: quietLog},
		Fallback: &OsascriptNotifier{Run: fallbackRuns.run, Logf: quietLog},
		Logf:     quietLog,
	}
	if err := c.Notify(context.Background(), Notification{Title: "T"}); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if len(fallbackRuns.calls) != 0 {
		t.Errorf("fallback should not run, got %d calls", len(fallbackRuns.calls))
	}
}

func TestCompositeErrorsWhenBothFail(t *testing.T) {
	c := &CompositeNotifier{
		Primary:  &TerminalNotifier{BinaryPath: "/tn", Run: (&recordRunner{err: errors.New("a")}).run, Logf: quietLog},
		Fallback: &OsascriptNotifier{Run: (&recordRunner{err: errors.New("b")}).run, Logf: quietLog},
		Logf:     quietLog,
	}
	if err := c.Notify(context.Background(), Notification{Title: "T"}); err == nil {
		t.Fatal("expected combined error")
	}
}

func TestCompositeWithoutPrimaryUsesFallback(t *testing.T) {
	fallbackRuns := &recordRunner{}
	c := &CompositeNotifier{Fallback: &OsascriptNotifier{Run: fallbackRuns.run, Logf: quietLog}, Logf: quietLog}
	if err := c.Notify(context.Background(), Notification{Title: "T"}); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if len(fallbackRuns.calls) != 1 {
		t.Fatalf("fallback calls = %d", len(fallbackRuns.calls))
	}
}

func TestCompositeWithoutFallbackErrors(t *testing.T) {
	c := &CompositeNotifier{Logf: quietLog}
	if err := c.Notify(context.Background(), Notification{Title: "T"}); err == nil {
		t.Fatal("expected error with no drivers")
	}
}

func TestSanitize(t *testing.T) {
	tests := []struct{ in, want string }{
		{"", ""},
		{"plain", "plain"},
		{"[x] y", " [x] y"},
		{"-dash", " -dash"},
		{"mid [x]", "mid [x]"},
	}
	for _, tc := range tests {
		if got := sanitize(tc.in); got != tc.want {
			t.Errorf("sanitize(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestHostOf(t *testing.T) {
	tests := []struct{ in, want string }{
		{"https://meet.google.com/abc-defg-hij", "meet.google.com"},
		{"https://us02web.zoom.us/j/12345?pwd=x", "us02web.zoom.us"},
		{"http://example.com", "example.com"},
		{"https://www.example.com/path", "example.com"},
		{"", ""},
		{"notaurl", "notaurl"},
	}
	for _, tc := range tests {
		if got := HostOf(tc.in); got != tc.want {
			t.Errorf("HostOf(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestIsWebURL(t *testing.T) {
	tests := []struct {
		in   string
		want bool
	}{
		{"https://meet.google.com/x", true},
		{"http://x", true},
		{"HTTPS://X", true},
		{"ftp://x", false},
		{"", false},
		{"meet.google.com", false},
	}
	for _, tc := range tests {
		if got := IsWebURL(tc.in); got != tc.want {
			t.Errorf("IsWebURL(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestTerminalNotifierNotificationsDisabled(t *testing.T) {
	rr := &recordRunner{
		out: []byte("Notifications are turned off for this application.\nEnable them in System Settings > Notifications"),
		err: errors.New("exit status 3"),
	}
	tn := &TerminalNotifier{BinaryPath: "/tn", Run: rr.run, Logf: quietLog}

	err := tn.Notify(context.Background(), Notification{Title: "x"})
	if !errors.Is(err, ErrNotificationsDisabled) {
		t.Fatalf("err = %v, want ErrNotificationsDisabled", err)
	}
	if !strings.Contains(err.Error(), "tccutil reset UserNotification") {
		t.Errorf("error should include the tccutil hint, got %v", err)
	}
}

func TestCompositeRecordsDriver(t *testing.T) {
	ok := &CompositeNotifier{
		Primary:  &TerminalNotifier{BinaryPath: "/tn", Run: (&recordRunner{}).run, Logf: quietLog},
		Fallback: &OsascriptNotifier{Run: (&recordRunner{}).run, Logf: quietLog},
		Logf:     quietLog,
	}
	if err := ok.Notify(context.Background(), Notification{Title: "T"}); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if got := ok.Driver(); got != DriverTerminalNotifier {
		t.Fatalf("Driver = %q, want %q", got, DriverTerminalNotifier)
	}

	fb := &CompositeNotifier{
		Primary:  &TerminalNotifier{BinaryPath: "/tn", Run: (&recordRunner{err: errors.New("nope")}).run, Logf: quietLog},
		Fallback: &OsascriptNotifier{Run: (&recordRunner{}).run, Logf: quietLog},
		Logf:     quietLog,
	}
	if err := fb.Notify(context.Background(), Notification{Title: "T"}); err != nil {
		t.Fatalf("Notify: %v", err)
	}
	if got := fb.Driver(); got != DriverOsascript {
		t.Fatalf("Driver = %q, want %q", got, DriverOsascript)
	}
}

func TestCompositeDriverEmptyBeforeUse(t *testing.T) {
	c := &CompositeNotifier{Logf: quietLog}
	if got := c.Driver(); got != "" {
		t.Fatalf("Driver = %q, want empty", got)
	}
}

func TestWithTimeout(t *testing.T) {
	// No caller deadline: a fresh deadline is applied.
	ctx, cancel := withTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, ok := ctx.Deadline(); !ok {
		t.Fatal("expected a deadline")
	}

	// An earlier caller deadline wins.
	parent, parentCancel := context.WithTimeout(context.Background(), time.Second)
	defer parentCancel()
	child, childCancel := withTimeout(parent, time.Minute)
	defer childCancel()
	deadline, ok := child.Deadline()
	if !ok {
		t.Fatal("expected a deadline")
	}
	parentDeadline, _ := parent.Deadline()
	if !deadline.Equal(parentDeadline) {
		t.Fatalf("deadline = %v, want the earlier %v", deadline, parentDeadline)
	}

	// A nil context must not panic.
	nilCtx, nilCancel := withTimeout(nil, time.Second)
	defer nilCancel()
	if nilCtx == nil {
		t.Fatal("expected a non-nil context")
	}
}

func TestTerminalNotifierArgsDoesNotMutateInput(t *testing.T) {
	n := Notification{Title: "[draft] sync", Message: "-note"}
	tn := &TerminalNotifier{BinaryPath: "/tn"}
	_ = tn.Args(n)
	if n.Title != "[draft] sync" || n.Message != "-note" {
		t.Fatal("Args must not mutate the caller's Notification")
	}
}

// install.sh can place a Homebrew-free terminal-notifier under ~/.local/opt;
// it must be discoverable even though it is not on PATH.
func TestFindTerminalNotifierFindsUserLocalBundle(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	bundle := filepath.Join(home, ".local", "opt", "terminal-notifier",
		"terminal-notifier.app", "Contents", "MacOS", "terminal-notifier")
	if err := os.MkdirAll(filepath.Dir(bundle), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bundle, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Homebrew's copy may also exist on the machine running this test, so search
	// only the candidates that live under the temp HOME.
	var candidates []string
	for _, c := range terminalNotifierCandidates() {
		if strings.HasPrefix(c, home) {
			candidates = append(candidates, c)
		}
	}
	if len(candidates) == 0 {
		t.Fatalf("no user-local candidate in %v", terminalNotifierCandidates())
	}

	notFound := func(string) (string, error) { return "", errors.New("not on PATH") }
	got, ok := findTerminalNotifier(notFound, candidates)
	if !ok {
		t.Fatalf("expected the ~/.local/opt bundle to be found in %v", candidates)
	}
	if got != bundle {
		t.Fatalf("found %q, want %q", got, bundle)
	}
}

func TestFindTerminalNotifierPrefersPATH(t *testing.T) {
	lookPath := func(string) (string, error) { return "/from/path/terminal-notifier", nil }
	got, ok := findTerminalNotifier(lookPath, []string{"/fallback/terminal-notifier"})
	if !ok || got != "/from/path/terminal-notifier" {
		t.Fatalf("got %q ok=%v, want the PATH hit", got, ok)
	}
}

func TestFindTerminalNotifierSkipsNonExecutable(t *testing.T) {
	dir := t.TempDir()
	plain := filepath.Join(dir, "terminal-notifier")
	if err := os.WriteFile(plain, []byte("not executable"), 0o644); err != nil {
		t.Fatal(err)
	}
	dirPath := filepath.Join(dir, "dir")
	if err := os.MkdirAll(dirPath, 0o755); err != nil {
		t.Fatal(err)
	}

	notFound := func(string) (string, error) { return "", errors.New("not on PATH") }
	if got, ok := findTerminalNotifier(notFound, []string{plain, dirPath}); ok {
		t.Fatalf("found %q, want nothing (non-executable file and a directory)", got)
	}
}

func TestTerminalNotifierCandidatesIncludesUserLocal(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	candidates := terminalNotifierCandidates()
	if len(candidates) < 3 {
		t.Fatalf("candidates = %v", candidates)
	}
	found := false
	for _, c := range candidates {
		if strings.HasPrefix(c, filepath.Join(home, ".local", "opt", "terminal-notifier")) {
			found = true
		}
	}
	if !found {
		t.Fatalf("no user-local candidate in %v", candidates)
	}
}
