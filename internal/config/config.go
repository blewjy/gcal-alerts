// Package config manages gcal-alerts configuration and all on-disk paths.
//
// All state lives under ~/.config/gcal-alerts (mode 0700), with sensitive files
// (credentials.json, token.json, state.json) written with 0600 permissions.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

const (
	// AppName is the program name, used in path construction and log prefixes.
	AppName = "gcal-alerts"

	// LaunchAgentLabel is the launchd job label for the background agent.
	LaunchAgentLabel = "com.gcal-alerts.agent"

	dirPerm  os.FileMode = 0o700
	filePerm os.FileMode = 0o600
	cfgPerm  os.FileMode = 0o644
)

// Default values applied by Load when config.json is absent or incomplete.
var (
	DefaultReminderMinutes = []int{5, 0}
	defaultConfig          = Config{
		CalendarID:          "primary",
		ReminderMinutes:     []int{5, 0},
		PollIntervalSeconds: 300,
		TickIntervalSeconds: 15,
		GraceWindowMinutes:  10,
		Sound:               "Glass",
	}
)

// Config is the user-tunable configuration persisted as config.json.
type Config struct {
	CalendarID          string `json:"calendar_id"`
	ReminderMinutes     []int  `json:"reminder_minutes"`
	PollIntervalSeconds int    `json:"poll_interval_seconds"`
	TickIntervalSeconds int    `json:"tick_interval_seconds"`
	GraceWindowMinutes  int    `json:"grace_window_minutes"`
	Sound               string `json:"sound"`
}

// Default returns a copy of the built-in default configuration.
func Default() Config {
	c := defaultConfig
	c.ReminderMinutes = append([]int(nil), defaultConfig.ReminderMinutes...)
	return c
}

// HomeDir returns the current user's home directory.
func HomeDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return home, nil
}

// ConfigDir returns ~/.config/gcal-alerts, creating it with 0700 if needed.
func ConfigDir() (string, error) {
	home, err := HomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, ".config", AppName)
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return "", fmt.Errorf("create config dir %s: %w", dir, err)
	}
	// MkdirAll honours umask; force the mode we promised.
	if err := os.Chmod(dir, dirPerm); err != nil {
		return "", fmt.Errorf("chmod config dir %s: %w", dir, err)
	}
	return dir, nil
}

// CredentialsPath returns ~/.config/gcal-alerts/credentials.json (0600).
func CredentialsPath() (string, error) {
	dir, err := ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "credentials.json"), nil
}

// TokenPath returns ~/.config/gcal-alerts/token.json (0600).
func TokenPath() (string, error) {
	dir, err := ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "token.json"), nil
}

// ConfigFilePath returns ~/.config/gcal-alerts/config.json (0644).
func ConfigFilePath() (string, error) {
	dir, err := ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

// StatePath returns ~/.config/gcal-alerts/state.json (0600).
func StatePath() (string, error) {
	dir, err := ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "state.json"), nil
}

// LogFilePath returns ~/Library/Logs/gcal-alerts.log.
func LogFilePath() (string, error) {
	home, err := HomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "Logs", AppName+".log"), nil
}

// LogDir returns ~/Library/Logs.
func LogDir() (string, error) {
	home, err := HomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "Logs"), nil
}

// LaunchAgentPlistPath returns ~/Library/LaunchAgents/com.gcal-alerts.agent.plist.
func LaunchAgentPlistPath() (string, error) {
	home, err := HomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "LaunchAgents", LaunchAgentLabel+".plist"), nil
}

// LaunchAgentDir returns ~/Library/LaunchAgents.
func LaunchAgentDir() (string, error) {
	home, err := HomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "LaunchAgents"), nil
}

// Load reads config.json, applying defaults for missing fields.
//
// A missing config.json is not an error: the default Config is returned.
func Load() (Config, error) {
	path, err := ConfigFilePath()
	if err != nil {
		return Config{}, err
	}
	return LoadFrom(path)
}

// LoadFrom reads configuration from an explicit path. A missing file yields
// defaults plus a nil error.
func LoadFrom(path string) (Config, error) {
	cfg := Default()

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cfg, nil
		}
		return Config{}, fmt.Errorf("read config %s: %w", path, err)
	}
	if len(data) == 0 {
		return cfg, nil
	}

	// Decode over the defaults so absent keys keep their default value.
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("parse config %s: %w", path, err)
	}

	cfg.applyDefaults()
	cfg.normalize()
	return cfg, nil
}

// Save writes the configuration to config.json with 0644 permissions.
func Save(cfg Config) error {
	path, err := ConfigFilePath()
	if err != nil {
		return err
	}
	return SaveTo(path, cfg)
}

// SaveTo writes the configuration to an explicit path.
func SaveTo(path string, cfg Config) error {
	cfg.applyDefaults()
	cfg.normalize()

	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("encode config: %w", err)
	}
	data = append(data, '\n')

	if err := os.MkdirAll(filepath.Dir(path), dirPerm); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	if err := os.WriteFile(path, data, cfgPerm); err != nil {
		return fmt.Errorf("write config %s: %w", path, err)
	}
	return os.Chmod(path, cfgPerm)
}

// applyDefaults fills in zero values with sensible defaults.
func (c *Config) applyDefaults() {
	if c.CalendarID == "" {
		c.CalendarID = defaultConfig.CalendarID
	}
	if len(c.ReminderMinutes) == 0 {
		c.ReminderMinutes = append([]int(nil), defaultConfig.ReminderMinutes...)
	}
	if c.PollIntervalSeconds <= 0 {
		c.PollIntervalSeconds = defaultConfig.PollIntervalSeconds
	}
	if c.TickIntervalSeconds <= 0 {
		c.TickIntervalSeconds = defaultConfig.TickIntervalSeconds
	}
	if c.GraceWindowMinutes <= 0 {
		c.GraceWindowMinutes = defaultConfig.GraceWindowMinutes
	}
	if c.Sound == "" {
		c.Sound = defaultConfig.Sound
	}
}

// normalize de-duplicates and sorts reminder offsets descending so that
// evaluation walks from the earliest warning to the most urgent (0).
func (c *Config) normalize() {
	if len(c.ReminderMinutes) == 0 {
		return
	}
	seen := make(map[int]struct{}, len(c.ReminderMinutes))
	out := make([]int, 0, len(c.ReminderMinutes))
	for _, m := range c.ReminderMinutes {
		if m < 0 {
			continue
		}
		if _, dup := seen[m]; dup {
			continue
		}
		seen[m] = struct{}{}
		out = append(out, m)
	}
	if len(out) == 0 {
		out = append([]int(nil), defaultConfig.ReminderMinutes...)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(out)))
	c.ReminderMinutes = out
}
