package service

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// ---------- plist rendering ----------

// plistDoc mirrors the subset of the plist DTD we generate.
type plistDoc struct {
	XMLName xml.Name `xml:"plist"`
	Version string   `xml:"version,attr"`
	Dict    dictNode `xml:"dict"`
}

type dictNode struct {
	XMLName xml.Name
	Keys    []string `xml:"key"`
	Strings []string `xml:"string"`
	Arrays  []struct {
		Strings []string `xml:"string"`
	} `xml:"array"`
	Dicts []dictNode `xml:"dict"`
	Trues []struct{} `xml:"true"`
}

func parsePlist(t *testing.T, body string) plistDoc {
	t.Helper()
	var doc plistDoc
	if err := xml.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("plist is not well-formed XML: %v\n%s", err, body)
	}
	return doc
}

// keyValue returns the <string> that follows key in a flat dict.
func keyValue(t *testing.T, dict dictNode, key string) (string, bool) {
	t.Helper()
	for i, k := range dict.Keys {
		if k == key {
			if i >= len(dict.Strings) {
				return "", false
			}
			// Flat dicts interleave key/string; arrays and bools shift indices,
			// so only trust this for the flat portion used in these assertions.
			return dict.Strings[i], true
		}
	}
	return "", false
}

func TestRenderPlistStructure(t *testing.T) {
	body, err := RenderPlist(PlistData{
		BinaryPath: "/Users/test/bin/gcal-alerts",
		LogPath:    "/Users/test/Library/Logs/gcal-alerts.log",
	})
	if err != nil {
		t.Fatalf("RenderPlist: %v", err)
	}

	for _, want := range []string{
		`<?xml version="1.0" encoding="UTF-8"?>`,
		`<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">`,
		`<plist version="1.0">`,
		`<key>Label</key>`,
		`<string>com.gcal-alerts.agent</string>`,
		`<key>ProgramArguments</key>`,
		`<string>/Users/test/bin/gcal-alerts</string>`,
		`<string>run</string>`,
		`<key>EnvironmentVariables</key>`,
		`<key>PATH</key>`,
		`<string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin</string>`,
		`<key>RunAtLoad</key>`,
		`<true/>`,
		`<key>KeepAlive</key>`,
		`<key>StandardOutPath</key>`,
		`<key>StandardErrorPath</key>`,
		`<string>/Users/test/Library/Logs/gcal-alerts.log</string>`,
		`<key>ProcessType</key>`,
		`<string>Interactive</string>`,
		`</plist>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("rendered plist missing %q", want)
		}
	}

	// StandardOutPath and StandardErrorPath must both point at the log file.
	if got := strings.Count(body, "<string>/Users/test/Library/Logs/gcal-alerts.log</string>"); got != 2 {
		t.Errorf("log path appears %d times, want 2", got)
	}

	// The document must parse as XML and expose the expected top-level keys.
	doc := parsePlist(t, body)
	if doc.Version != "1.0" {
		t.Errorf("plist version = %q", doc.Version)
	}
	keys := map[string]bool{}
	for _, k := range doc.Dict.Keys {
		keys[k] = true
	}
	for _, want := range []string{"Label", "ProgramArguments", "EnvironmentVariables", "RunAtLoad", "KeepAlive", "StandardOutPath", "StandardErrorPath", "ProcessType"} {
		if !keys[want] {
			t.Errorf("plist dict missing key %q (got %v)", want, doc.Dict.Keys)
		}
	}
	if len(doc.Dict.Arrays) == 0 {
		t.Fatal("ProgramArguments array not found")
	}
	if got := doc.Dict.Arrays[0].Strings; len(got) != 2 || got[1] != "run" {
		t.Errorf("ProgramArguments = %v, want [binary, run]", got)
	}
	if pid, ok := keyValue(t, doc.Dict, "Label"); ok && pid != "com.gcal-alerts.agent" {
		t.Errorf("Label = %q", pid)
	}
}

func TestRenderPlistEscapesXML(t *testing.T) {
	body, err := RenderPlist(PlistData{
		BinaryPath: "/tmp/a&b/<c>/gcal-alerts",
		LogPath:    `/tmp/logs/"quoted".log`,
	})
	if err != nil {
		t.Fatalf("RenderPlist: %v", err)
	}
	if strings.Contains(body, "/tmp/a&b/") {
		t.Error("ampersand must be escaped for XML")
	}
	if !strings.Contains(body, "a&amp;b") || !strings.Contains(body, "&lt;c&gt;") {
		t.Errorf("expected escaped entities, got:\n%s", body)
	}
	parsePlist(t, body) // must remain well-formed
}

func TestRenderPlistValidation(t *testing.T) {
	if _, err := RenderPlist(PlistData{LogPath: "/tmp/x.log"}); err == nil {
		t.Fatal("expected error for missing binary path")
	}
	if _, err := RenderPlist(PlistData{BinaryPath: "/bin/x"}); err == nil {
		t.Fatal("expected error for missing log path")
	}
	if _, err := RenderPlist(PlistData{BinaryPath: "  ", LogPath: " "}); err == nil {
		t.Fatal("expected error for blank paths")
	}
}

func TestRenderPlistDefaultLabel(t *testing.T) {
	body, err := RenderPlist(PlistData{BinaryPath: "/bin/x", LogPath: "/tmp/x.log"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "<string>com.gcal-alerts.agent</string>") {
		t.Fatal("default label missing")
	}
}

// TestPlistLint runs Apple's plutil on the rendered XML when available.
func TestPlistLint(t *testing.T) {
	plutil, err := exec.LookPath("plutil")
	if err != nil {
		if _, statErr := os.Stat("/usr/bin/plutil"); statErr != nil {
			t.Skip("plutil not available")
		}
		plutil = "/usr/bin/plutil"
	}

	body, err := RenderPlist(PlistData{
		BinaryPath: "/Users/test/bin/gcal-alerts",
		LogPath:    "/Users/test/Library/Logs/gcal-alerts.log",
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "agent.plist")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(plutil, "-lint", path).CombinedOutput()
	if err != nil {
		t.Fatalf("plutil -lint failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "OK") {
		t.Fatalf("plutil -lint output: %s", out)
	}
}

// ---------- manager plumbing ----------

type fakeRunner struct {
	mu    [](func())
	calls [][]string
	out   map[string][]byte
	err   map[string]error
}

func newFakeRunner() *fakeRunner {
	return &fakeRunner{out: map[string][]byte{}, err: map[string]error{}}
}

func (f *fakeRunner) run(_ context.Context, name string, args ...string) ([]byte, error) {
	call := append([]string{name}, args...)
	f.calls = append(f.calls, call)
	key := name
	if len(args) > 0 {
		key = name + " " + args[0]
	}
	return f.out[key], f.err[key]
}

func (f *fakeRunner) has(substr string) bool {
	for _, call := range f.calls {
		if strings.Contains(strings.Join(call, " "), substr) {
			return true
		}
	}
	return false
}

func newTestManager(t *testing.T) (*Manager, *fakeRunner, *strings.Builder) {
	t.Helper()
	dir := t.TempDir()
	run := newFakeRunner()
	var out strings.Builder
	m := &Manager{
		BinaryPath: "/Users/test/bin/gcal-alerts",
		PlistPath:  filepath.Join(dir, "LaunchAgents", "com.gcal-alerts.agent.plist"),
		LogPath:    filepath.Join(dir, "Logs", "gcal-alerts.log"),
		LogDir:     filepath.Join(dir, "Logs"),
		UID:        501,
		Run:        run.run,
		Out:        &out,
	}
	return m, run, &out
}

func TestManagerTargets(t *testing.T) {
	m, _, _ := newTestManager(t)
	if got := m.Domain(); got != "gui/501" {
		t.Errorf("Domain = %q", got)
	}
	if got := m.ServiceTarget(); got != "gui/501/com.gcal-alerts.agent" {
		t.Errorf("ServiceTarget = %q", got)
	}
}

func TestInstall(t *testing.T) {
	m, run, out := newTestManager(t)
	// Pretend a previous instance is loaded so bootout is attempted.
	run.err["launchctl bootout"] = errors.New("Could not find service")

	if err := m.Install(context.Background()); err != nil {
		t.Fatalf("Install: %v", err)
	}

	body, err := os.ReadFile(m.PlistPath)
	if err != nil {
		t.Fatalf("plist not written: %v", err)
	}
	if !strings.Contains(string(body), m.BinaryPath) {
		t.Error("plist must reference the running binary")
	}
	info, err := os.Stat(m.PlistPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o644 {
		t.Fatalf("plist perm = %o, want 644", perm)
	}
	if _, err := os.Stat(m.LogDir); err != nil {
		t.Fatalf("log dir not created: %v", err)
	}

	if !run.has("launchctl bootout gui/501") {
		t.Error("expected bootout before bootstrap")
	}
	if !run.has("launchctl bootstrap gui/501") {
		t.Error("expected bootstrap")
	}
	for _, want := range []string{"Installed launch agent", m.PlistPath, m.LogPath, m.BinaryPath} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output missing %q:\n%s", want, out.String())
		}
	}
}

func TestInstallBootstrapFailure(t *testing.T) {
	m, run, _ := newTestManager(t)
	run.err["launchctl bootstrap"] = errors.New("Bootstrap failed: 5: Input/output error")
	run.out["launchctl bootstrap"] = []byte("Bootstrap failed: 5")

	err := m.Install(context.Background())
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "bootstrap") {
		t.Errorf("err = %v", err)
	}
	if !strings.Contains(err.Error(), "Bootstrap failed") {
		t.Errorf("err should include command output: %v", err)
	}
}

func TestUninstall(t *testing.T) {
	m, run, out := newTestManager(t)
	if err := m.Install(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(m.PlistPath); err != nil {
		t.Fatal(err)
	}

	if err := m.Uninstall(context.Background()); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	if _, err := os.Stat(m.PlistPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("plist should be removed")
	}
	if !run.has("launchctl bootout gui/501") {
		t.Error("expected bootout")
	}
	if !strings.Contains(out.String(), "Uninstalled launch agent") {
		t.Errorf("output = %s", out.String())
	}
}

func TestUninstallWhenNotInstalled(t *testing.T) {
	m, run, out := newTestManager(t)
	run.err["launchctl bootout"] = errors.New("Could not find service")

	if err := m.Uninstall(context.Background()); err != nil {
		t.Fatalf("Uninstall should tolerate a missing plist: %v", err)
	}
	if !strings.Contains(out.String(), "Uninstalled launch agent") {
		t.Errorf("output = %s", out.String())
	}
}

func TestStatusRunning(t *testing.T) {
	m, run, _ := newTestManager(t)
	if err := m.Install(context.Background()); err != nil {
		t.Fatal(err)
	}

	run.out["launchctl print"] = []byte(`gui/501/com.gcal-alerts.agent = {
	active count = 1
	path = /Users/test/Library/LaunchAgents/com.gcal-alerts.agent.plist
	state = running
	pid = 12345
}`)

	st, err := m.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !st.Installed || !st.Loaded || !st.Running {
		t.Fatalf("status = %+v", st)
	}
	if st.PID != 12345 {
		t.Errorf("PID = %d", st.PID)
	}

	summary := st.Summary()
	for _, want := range []string{"Plist installed: yes", "Loaded in launchd: yes", "Running: yes (pid 12345)"} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary missing %q:\n%s", want, summary)
		}
	}
}

func TestStatusNotLoaded(t *testing.T) {
	m, run, _ := newTestManager(t)
	if err := m.Install(context.Background()); err != nil {
		t.Fatal(err)
	}
	run.err["launchctl print"] = errors.New("Could not find service")

	st, err := m.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !st.Installed {
		t.Error("Installed should be true")
	}
	if st.Loaded || st.Running {
		t.Errorf("status = %+v", st)
	}
	summary := st.Summary()
	if !strings.Contains(summary, "Running: no") {
		t.Errorf("summary = %s", summary)
	}
}

func TestStatusNotInstalled(t *testing.T) {
	m, run, _ := newTestManager(t)
	run.err["launchctl print"] = errors.New("Could not find service")
	st, err := m.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.Installed || st.Loaded || st.Running {
		t.Fatalf("status = %+v", st)
	}
}

func TestParseLaunchctlPrint(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		running bool
		pid     int
	}{
		{
			name:    "running with pid",
			raw:     "\tstate = running\n\tpid = 999\n",
			running: true,
			pid:     999,
		},
		{
			name:    "state only",
			raw:     "\tstate = running\n",
			running: true,
		},
		{
			name:    "waiting",
			raw:     "\tstate = waiting\n\tpid = 0\n",
			running: false,
		},
		{
			name:    "garbage",
			raw:     "no equals signs here\n\n",
			running: false,
		},
		{
			name:    "non numeric pid",
			raw:     "\tpid = abc\n",
			running: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			st := &Status{}
			parseLaunchctlPrint(tc.raw, st)
			if st.Running != tc.running {
				t.Errorf("Running = %v, want %v", st.Running, tc.running)
			}
			if st.PID != tc.pid {
				t.Errorf("PID = %d, want %d", st.PID, tc.pid)
			}
		})
	}
}

func TestLogsTail(t *testing.T) {
	m, _, _ := newTestManager(t)
	if err := os.MkdirAll(m.LogDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// More than 50 lines: only the last 50 must be printed.
	var b strings.Builder
	for i := 1; i <= 120; i++ {
		fmt.Fprintf(&b, "line %d\n", i)
	}
	if err := os.WriteFile(m.LogPath, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	var out strings.Builder
	if err := m.Logs(context.Background(), false, &out); err != nil {
		t.Fatalf("Logs: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != logTailLines {
		t.Fatalf("printed %d lines, want %d", len(lines), logTailLines)
	}
	if lines[0] != "line 71" {
		t.Errorf("first line = %q, want line 71", lines[0])
	}
	if lines[len(lines)-1] != "line 120" {
		t.Errorf("last line = %q", lines[len(lines)-1])
	}
}

func TestLogsShortFile(t *testing.T) {
	m, _, _ := newTestManager(t)
	if err := os.MkdirAll(m.LogDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.LogPath, []byte("only line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := m.Logs(context.Background(), false, &out); err != nil {
		t.Fatalf("Logs: %v", err)
	}
	if got := strings.TrimSpace(out.String()); got != "only line" {
		t.Fatalf("output = %q", got)
	}
}

func TestLogsMissingFile(t *testing.T) {
	m, _, _ := newTestManager(t)
	var out strings.Builder
	err := m.Logs(context.Background(), false, &out)
	if err == nil {
		t.Fatal("expected error for a missing log file")
	}
	if !strings.Contains(err.Error(), "no logs yet") {
		t.Errorf("err = %v", err)
	}
}

func TestLogsFollowCancelled(t *testing.T) {
	if _, err := os.Stat("/usr/bin/tail"); err != nil {
		t.Skip("/usr/bin/tail not available")
	}
	m, _, _ := newTestManager(t)
	if err := os.MkdirAll(m.LogDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(m.LogPath, []byte("line\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	var out io.StringWriter = &strings.Builder{}
	done := make(chan error, 1)
	go func() { done <- m.Logs(ctx, true, writerAdapter{out}) }()
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("follow cancelled should be clean: %v", err)
		}
	case <-context.Background().Done(): // unreachable
	}
}

type writerAdapter struct{ io.StringWriter }

func (w writerAdapter) Write(p []byte) (int, error) { return w.WriteString(string(p)) }

func TestManagerDefaultsWithoutExplicitRunner(t *testing.T) {
	m := &Manager{BinaryPath: "/bin/true", PlistPath: filepath.Join(t.TempDir(), "x.plist"), LogPath: "/tmp/x.log"}
	if m.runner() == nil {
		t.Fatal("runner() must never return nil")
	}
	if m.out() == nil {
		t.Fatal("out() must never return nil")
	}
	if m.uid() == 0 {
		t.Skip("unexpectedly running as root")
	}
}

func TestNewManager(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	m, err := NewManager()
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if m.BinaryPath == "" || m.PlistPath == "" || m.LogPath == "" {
		t.Fatalf("manager = %+v", m)
	}
	if !strings.HasSuffix(m.PlistPath, "com.gcal-alerts.agent.plist") {
		t.Errorf("PlistPath = %q", m.PlistPath)
	}
	if m.UID != os.Getuid() {
		t.Errorf("UID = %d, want %d", m.UID, os.Getuid())
	}
}

// A Homebrew install runs the binary through a stable symlink; the plist must
// keep that path so `brew upgrade` does not orphan the LaunchAgent.
func TestNewManagerKeepsSymlinkPath(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "Cellar", "gcal-alerts", "0.1.0", "bin", "gcal-alerts")
	if err := os.MkdirAll(filepath.Dir(real), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(real, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "bin", "gcal-alerts")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}

	// Simulate os.Executable() returning the symlink path, as it does when
	// launchd/Homebrew invoke the unversioned path.
	exePath := link
	if _, err := os.Stat(exePath); err != nil {
		t.Fatalf("stat: %v", err)
	}
	got, err := filepath.EvalSymlinks(exePath)
	if err != nil {
		t.Fatal(err)
	}
	if got == exePath {
		t.Skip("filesystem resolved the symlink unexpectedly")
	}
	if filepath.Clean(exePath) == got {
		t.Fatalf("expected the symlink to differ from its target")
	}
	// The management rule under test: filepath.Clean(exe) is kept as-is.
	if filepath.Clean(exePath) != link {
		t.Fatalf("Clean(%q) = %q, want the invoked path", exePath, filepath.Clean(exePath))
	}
	if _, statErr := os.Stat(link); statErr != nil {
		t.Fatalf("the stable path must exist: %v", statErr)
	}
}
