package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// withTempHome points HOME at a fresh temp dir for the duration of the test.
func withTempHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	return home
}

func TestDefaultConfig(t *testing.T) {
	cfg := Default()
	want := Config{
		CalendarID:          "primary",
		ReminderMinutes:     []int{5, 0},
		PollIntervalSeconds: 300,
		TickIntervalSeconds: 15,
		GraceWindowMinutes:  10,
		Sound:               "Glass",
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("Default() = %+v, want %+v", cfg, want)
	}
}

func TestDefaultReturnsIndependentSlice(t *testing.T) {
	a := Default()
	a.ReminderMinutes[0] = 99
	if Default().ReminderMinutes[0] != 5 {
		t.Fatal("Default() must not share the ReminderMinutes backing array")
	}
}

func TestPaths(t *testing.T) {
	home := withTempHome(t)
	wantDir := filepath.Join(home, ".config", AppName)

	dir, err := ConfigDir()
	if err != nil {
		t.Fatalf("ConfigDir: %v", err)
	}
	if dir != wantDir {
		t.Fatalf("ConfigDir = %q, want %q", dir, wantDir)
	}

	cases := map[string]func() (string, error){
		filepath.Join(dir, "credentials.json"): CredentialsPath,
		filepath.Join(dir, "token.json"):       TokenPath,
		filepath.Join(dir, "config.json"):      ConfigFilePath,
		filepath.Join(dir, "state.json"):       StatePath,
	}
	for want, fn := range cases {
		got, err := fn()
		if err != nil {
			t.Fatalf("%s: %v", want, err)
		}
		if got != want {
			t.Errorf("path = %q, want %q", got, want)
		}
	}

	logPath, err := LogFilePath()
	if err != nil {
		t.Fatalf("LogFilePath: %v", err)
	}
	if want := filepath.Join(home, "Library", "Logs", AppName+".log"); logPath != want {
		t.Errorf("LogFilePath = %q, want %q", logPath, want)
	}

	plist, err := LaunchAgentPlistPath()
	if err != nil {
		t.Fatalf("LaunchAgentPlistPath: %v", err)
	}
	if want := filepath.Join(home, "Library", "LaunchAgents", LaunchAgentLabel+".plist"); plist != want {
		t.Errorf("LaunchAgentPlistPath = %q, want %q", plist, want)
	}
}

func TestConfigDirPermissions(t *testing.T) {
	withTempHome(t)
	dir, err := ConfigDir()
	if err != nil {
		t.Fatalf("ConfigDir: %v", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("config dir perm = %o, want 700", perm)
	}

	// Idempotent: a second call must not fail and must keep 0700.
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ConfigDir(); err != nil {
		t.Fatalf("ConfigDir second call: %v", err)
	}
	info, _ = os.Stat(dir)
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("config dir perm after repair = %o, want 700", perm)
	}
}

func TestLoadMissingFileReturnsDefaults(t *testing.T) {
	withTempHome(t)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load on missing file: %v", err)
	}
	if !reflect.DeepEqual(cfg, Default()) {
		t.Fatalf("Load = %+v, want defaults", cfg)
	}
}

func TestLoadOverridesAndDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	body := `{"calendar_id":"work@example.com","reminder_minutes":[0,15,5],"sound":"Ping"}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := LoadFrom(path)
	if err != nil {
		t.Fatalf("LoadFrom: %v", err)
	}
	if cfg.CalendarID != "work@example.com" {
		t.Errorf("CalendarID = %q", cfg.CalendarID)
	}
	if cfg.Sound != "Ping" {
		t.Errorf("Sound = %q", cfg.Sound)
	}
	// Descending order is required by the evaluation loop.
	if want := []int{15, 5, 0}; !reflect.DeepEqual(cfg.ReminderMinutes, want) {
		t.Errorf("ReminderMinutes = %v, want %v", cfg.ReminderMinutes, want)
	}
	// Unspecified fields keep defaults.
	if cfg.PollIntervalSeconds != 300 || cfg.TickIntervalSeconds != 15 || cfg.GraceWindowMinutes != 10 {
		t.Errorf("defaults not applied: %+v", cfg)
	}
}

func TestLoadEmptyFileReturnsDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFrom(path)
	if err != nil {
		t.Fatalf("LoadFrom empty: %v", err)
	}
	if !reflect.DeepEqual(cfg, Default()) {
		t.Fatalf("got %+v, want defaults", cfg)
	}
}

func TestLoadInvalidJSON(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFrom(path); err == nil {
		t.Fatal("expected error for malformed JSON")
	}
}

func TestLoadNormalizesReminders(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"reminder_minutes":[0,0,5,-3]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFrom(path)
	if err != nil {
		t.Fatalf("LoadFrom: %v", err)
	}
	if want := []int{5, 0}; !reflect.DeepEqual(cfg.ReminderMinutes, want) {
		t.Fatalf("ReminderMinutes = %v, want %v", cfg.ReminderMinutes, want)
	}
}

func TestSaveRoundTrip(t *testing.T) {
	withTempHome(t)
	cfg := Config{
		CalendarID:          "team@example.com",
		ReminderMinutes:     []int{0, 10},
		PollIntervalSeconds: 120,
		TickIntervalSeconds: 5,
		GraceWindowMinutes:  3,
		Sound:               "Basso",
	}
	if err := Save(cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}

	path, err := ConfigFilePath()
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o644 {
		t.Fatalf("config.json perm = %o, want 644", perm)
	}

	loaded, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	cfg.ReminderMinutes = []int{10, 0} // normalized on save
	if !reflect.DeepEqual(loaded, cfg) {
		t.Fatalf("round trip = %+v, want %+v", loaded, cfg)
	}

	// Confirm the on-disk encoding uses the documented JSON keys.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("file is not valid JSON: %v", err)
	}
	for _, key := range []string{"calendar_id", "reminder_minutes", "poll_interval_seconds", "tick_interval_seconds", "grace_window_minutes", "sound"} {
		if _, ok := decoded[key]; !ok {
			t.Errorf("config.json missing key %q", key)
		}
	}
}

func TestSaveAppliesDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := SaveTo(path, Config{}); err != nil {
		t.Fatalf("SaveTo: %v", err)
	}
	loaded, err := LoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(loaded, Default()) {
		t.Fatalf("got %+v, want defaults", loaded)
	}
}
