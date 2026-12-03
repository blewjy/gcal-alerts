// Package service manages the macOS LaunchAgent that keeps gcal-alerts running in
// the background.
package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"text/template"

	"github.com/blewjy/gcal-alerts/internal/config"
)

// logTailLines is how much history `service logs` prints.
const logTailLines = 50

// plistTemplate is the LaunchAgent definition. Keep this in sync with the spec.
const plistTemplate = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>{{.Label}}</string>
    <key>ProgramArguments</key>
    <array>
        <string>{{.BinaryPath}}</string>
        <string>run</string>
    </array>
    <key>EnvironmentVariables</key>
    <dict>
        <key>PATH</key>
        <string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin</string>
    </dict>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
    <key>StandardOutPath</key>
    <string>{{.LogPath}}</string>
    <key>StandardErrorPath</key>
    <string>{{.LogPath}}</string>
    <key>ProcessType</key>
    <string>Interactive</string>
</dict>
</plist>
`

// PlistData is the template's view of the agent definition.
type PlistData struct {
	Label      string
	BinaryPath string
	LogPath    string
}

// RenderPlist renders the LaunchAgent plist XML.
func RenderPlist(data PlistData) (string, error) {
	if data.Label == "" {
		data.Label = config.LaunchAgentLabel
	}
	if strings.TrimSpace(data.BinaryPath) == "" {
		return "", errors.New("plist: binary path is required")
	}
	if strings.TrimSpace(data.LogPath) == "" {
		return "", errors.New("plist: log path is required")
	}

	tmpl, err := template.New("plist").Option("missingkey=error").Parse(plistTemplate)
	if err != nil {
		return "", fmt.Errorf("parse plist template: %w", err)
	}
	var buf bytes.Buffer
	data.BinaryPath = xmlEscape(data.BinaryPath)
	data.LogPath = xmlEscape(data.LogPath)
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("render plist: %w", err)
	}
	return buf.String(), nil
}

// xmlEscape escapes the five XML predefined entities for safe interpolation.
func xmlEscape(s string) string {
	r := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		`"`, "&quot;",
		"'", "&apos;",
	)
	return r.Replace(s)
}

// Runner executes a command and returns its combined output.
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// execRun is the production Runner.
func execRun(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

// Status describes the installed agent.
type Status struct {
	PlistPath string
	Installed bool
	Loaded    bool
	Running   bool
	PID       int
	// Raw is the `launchctl print` output, useful for troubleshooting.
	Raw string
}

// Summary renders a human-readable multi-line status.
func (s *Status) Summary() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Plist:   %s\n", s.PlistPath)
	if s.Installed {
		fmt.Fprintln(&b, "Plist installed: yes")
	} else {
		fmt.Fprintln(&b, "Plist installed: no")
	}
	if s.Loaded {
		fmt.Fprintln(&b, "Loaded in launchd: yes")
	} else {
		fmt.Fprintln(&b, "Loaded in launchd: no")
	}
	if s.Running {
		fmt.Fprintf(&b, "Running: yes (pid %d)\n", s.PID)
	} else {
		fmt.Fprintln(&b, "Running: no")
	}
	return b.String()
}

// Manager performs LaunchAgent operations.
type Manager struct {
	BinaryPath string
	PlistPath  string
	LogPath    string
	LogDir     string
	UID        int
	Run        Runner
	Out        io.Writer
}

// NewManager builds a Manager with real paths and the current uid.
func NewManager() (*Manager, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolve executable path: %w", err)
	}
	// Keep the path as invoked. Homebrew starts the binary through the stable
	// /opt/homebrew/bin/gcal-alerts symlink; resolving it would bake the versioned
	// Cellar path into the plist, and `brew upgrade` deletes that directory —
	// orphaning the LaunchAgent. Only resolve if the invoked path is unusable.
	exe = filepath.Clean(exe)
	if _, statErr := os.Stat(exe); statErr != nil {
		if resolved, resolveErr := filepath.EvalSymlinks(exe); resolveErr == nil {
			exe = resolved
		}
	}
	plistPath, err := config.LaunchAgentPlistPath()
	if err != nil {
		return nil, err
	}
	logPath, err := config.LogFilePath()
	if err != nil {
		return nil, err
	}
	logDir, err := config.LogDir()
	if err != nil {
		return nil, err
	}
	return &Manager{
		BinaryPath: exe,
		PlistPath:  plistPath,
		LogPath:    logPath,
		LogDir:     logDir,
		UID:        os.Getuid(),
		Run:        execRun,
		Out:        os.Stdout,
	}, nil
}

func (m *Manager) runner() Runner {
	if m.Run != nil {
		return m.Run
	}
	return execRun
}

func (m *Manager) out() io.Writer {
	if m.Out != nil {
		return m.Out
	}
	return os.Stdout
}

func (m *Manager) uid() int {
	if m.UID != 0 {
		return m.UID
	}
	return os.Getuid()
}

// Domain returns the launchd domain target, e.g. "gui/501".
func (m *Manager) Domain() string { return fmt.Sprintf("gui/%d", m.uid()) }

// ServiceTarget returns the launchd service target.
func (m *Manager) ServiceTarget() string {
	return m.Domain() + "/" + config.LaunchAgentLabel
}

// PlistXML renders the plist for this manager.
func (m *Manager) PlistXML() (string, error) {
	return RenderPlist(PlistData{
		Label:      config.LaunchAgentLabel,
		BinaryPath: m.BinaryPath,
		LogPath:    m.LogPath,
	})
}

// Install writes the plist and loads it into launchd.
func (m *Manager) Install(ctx context.Context) error {
	xml, err := m.PlistXML()
	if err != nil {
		return err
	}

	if dir := filepath.Dir(m.PlistPath); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create LaunchAgents dir: %w", err)
		}
	}
	if m.LogDir != "" {
		if err := os.MkdirAll(m.LogDir, 0o755); err != nil {
			return fmt.Errorf("create log dir: %w", err)
		}
	}
	if err := os.WriteFile(m.PlistPath, []byte(xml), 0o644); err != nil {
		return fmt.Errorf("write plist %s: %w", m.PlistPath, err)
	}
	if err := os.Chmod(m.PlistPath, 0o644); err != nil {
		return fmt.Errorf("chmod plist: %w", err)
	}

	// Boot out any existing instance first; failing means "not loaded yet".
	_, _ = m.runner()(ctx, "launchctl", "bootout", m.Domain(), m.PlistPath)

	if out, err := m.runner()(ctx, "launchctl", "bootstrap", m.Domain(), m.PlistPath); err != nil {
		return fmt.Errorf("launchctl bootstrap %s: %w (output: %s)", m.Domain(), err, strings.TrimSpace(string(out)))
	}

	fmt.Fprintf(m.out(), "Installed launch agent %s\n", config.LaunchAgentLabel)
	fmt.Fprintf(m.out(), "  Plist: %s\n", m.PlistPath)
	fmt.Fprintf(m.out(), "  Logs:  %s\n", m.LogPath)
	fmt.Fprintf(m.out(), "  Binary: %s\n", m.BinaryPath)
	return nil
}

// Uninstall unloads and removes the LaunchAgent.
func (m *Manager) Uninstall(ctx context.Context) error {
	out, bootoutErr := m.runner()(ctx, "launchctl", "bootout", m.Domain(), m.PlistPath)

	removeErr := os.Remove(m.PlistPath)
	if removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		return fmt.Errorf("remove plist %s: %w", m.PlistPath, removeErr)
	}
	if bootoutErr != nil && removeErr == nil {
		// launchctl reports "no such process" when the agent was not loaded,
		// which is fine when the plist also did not exist.
		fmt.Fprintf(m.out(), "Note: launchctl bootout reported: %v\n", strings.TrimSpace(string(out)))
	}

	fmt.Fprintf(m.out(), "Uninstalled launch agent %s\n", config.LaunchAgentLabel)
	fmt.Fprintf(m.out(), "  Removed: %s\n", m.PlistPath)
	return nil
}

// Status inspects the plist and asks launchctl about the job.
func (m *Manager) Status(ctx context.Context) (*Status, error) {
	st := &Status{PlistPath: m.PlistPath}

	if _, err := os.Stat(m.PlistPath); err == nil {
		st.Installed = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("stat plist: %w", err)
	}

	out, err := m.runner()(ctx, "launchctl", "print", m.ServiceTarget())
	st.Raw = string(out)
	if err != nil {
		// "Could not find service" simply means the job is not loaded, which is
		// a normal state rather than a failure.
		return st, nil
	}

	st.Loaded = true
	parseLaunchctlPrint(string(out), st)
	return st, nil
}

// parseLaunchctlPrint extracts state and pid from `launchctl print` output.
func parseLaunchctlPrint(raw string, st *Status) {
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		key, value, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		switch key {
		case "pid":
			if pid, err := strconv.Atoi(value); err == nil && pid > 0 {
				st.PID = pid
				st.Running = true
			}
		case "state":
			if strings.HasPrefix(value, "running") {
				st.Running = true
			}
		}
	}
}

// Logs prints the last 50 log lines, optionally following the file.
func (m *Manager) Logs(ctx context.Context, follow bool, out io.Writer) error {
	if out == nil {
		out = m.out()
	}
	if _, err := os.Stat(m.LogPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("no logs yet at %s (start the service with `gcal-alerts service install`)", m.LogPath)
		}
		return fmt.Errorf("stat log file: %w", err)
	}

	if follow {
		args := []string{"-n", strconv.Itoa(logTailLines), "-f", m.LogPath}
		cmd := exec.CommandContext(ctx, "/usr/bin/tail", args...)
		cmd.Stdout = out
		cmd.Stderr = out
		if err := cmd.Run(); err != nil {
			if ctx.Err() != nil {
				return nil // Ctrl-C on a follow is a clean exit
			}
			return fmt.Errorf("tail -f %s: %w", m.LogPath, err)
		}
		return nil
	}

	data, err := os.ReadFile(m.LogPath)
	if err != nil {
		return fmt.Errorf("read log file: %w", err)
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return nil
	}
	if len(lines) > logTailLines {
		lines = lines[len(lines)-logTailLines:]
	}
	_, err = fmt.Fprintln(out, strings.Join(lines, "\n"))
	return err
}
