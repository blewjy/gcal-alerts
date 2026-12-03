package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/api/googleapi"

	"github.com/blewjy/gcal-alerts/internal/calendar"
	"github.com/blewjy/gcal-alerts/internal/notify"
)

// ---------------------------------------------------------------------------
// Test doubles
// ---------------------------------------------------------------------------

type recordingNotifier struct {
	mu    sync.Mutex
	notes []notify.Notification
	err   error
}

func (r *recordingNotifier) Notify(_ context.Context, n notify.Notification) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	r.notes = append(r.notes, n)
	return nil
}

func (r *recordingNotifier) Notes() []notify.Notification {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]notify.Notification(nil), r.notes...)
}

func (r *recordingNotifier) SetErr(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = err
}

type fakeFetcher struct {
	mu     sync.Mutex
	events []calendar.Event
	err    error
	calls  int
}

func (f *fakeFetcher) FetchUpcoming(_ context.Context, _ string) ([]calendar.Event, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	// Make a defensive copy so callers cannot mutate injected fixtures.
	out := make([]calendar.Event, len(f.events))
	copy(out, f.events)
	return out, nil
}

func (f *fakeFetcher) setEvents(evs []calendar.Event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = evs
}

func (f *fakeFetcher) setErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = err
}

func (f *fakeFetcher) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func mustTime(t *testing.T, value string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatalf("parse %q: %v", value, err)
	}
	return ts
}

// fixture builds a daemon with a 10:00 UTC meeting and no seeded state.
func fixture(t *testing.T, opts ...func(*Options)) (*Daemon, *recordingNotifier, *fakeFetcher, *State) {
	t.Helper()

	statePath := filepath.Join(t.TempDir(), "state.json")
	state, err := LoadState(statePath)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}

	note := &recordingNotifier{}
	fetch := &fakeFetcher{}
	events := []calendar.Event{{
		ID:         "evt-1",
		Title:      "Standup",
		Start:      mustTime(t, "2026-01-02T10:00:00Z"),
		End:        mustTime(t, "2026-01-02T10:30:00Z"),
		MeetingURL: "https://meet.google.com/abc-defg-hij",
		HtmlLink:   "https://calendar.google.com/event?eid=evt-1",
	}}

	o := Options{
		Config: Config{
			CalendarID:      "primary",
			ReminderMinutes: []int{5, 0},
			PollInterval:    time.Hour, // avoid surprise syncs in evaluation tests
			TickInterval:    15 * time.Second,
			GraceWindow:     10 * time.Minute,
			Sound:           "Glass",
		},
		Fetcher:  fetch,
		Notifier: note,
		State:    state,
		Now:      func() time.Time { return mustTime(t, "2026-01-02T10:00:00Z") },
		Logf:     func(string, ...any) {},
	}
	for _, fn := range opts {
		fn(&o)
	}

	fetch.setEvents(events)

	d, err := New(o)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	d.SetEvents(events)
	return d, note, fetch, state
}

// ---------------------------------------------------------------------------
// Config defaults
// ---------------------------------------------------------------------------

func TestConfigDefaults(t *testing.T) {
	d, err := New(Options{State: NewState(filepath.Join(t.TempDir(), "s.json"))})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cfg := d.Config()
	if cfg.CalendarID != "primary" {
		t.Errorf("CalendarID = %q", cfg.CalendarID)
	}
	if cfg.PollInterval != DefaultPollInterval || cfg.TickInterval != DefaultTickInterval || cfg.GraceWindow != DefaultGraceWindow {
		t.Errorf("timings = %+v", cfg)
	}
	if cfg.Sound != "Glass" {
		t.Errorf("Sound = %q", cfg.Sound)
	}
	if len(cfg.ReminderMinutes) != 2 || cfg.ReminderMinutes[0] != 5 || cfg.ReminderMinutes[1] != 0 {
		t.Errorf("ReminderMinutes = %v", cfg.ReminderMinutes)
	}
	if cfg.AuthAlertInterval != DefaultAuthAlertInterval {
		t.Errorf("AuthAlertInterval = %v", cfg.AuthAlertInterval)
	}
}

func TestConfigSortsRemindersDescending(t *testing.T) {
	d, err := New(Options{
		Config: Config{ReminderMinutes: []int{0, 30, 5}},
		State:  NewState(filepath.Join(t.TempDir(), "s.json")),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	got := d.Config().ReminderMinutes
	want := []int{30, 5, 0}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ReminderMinutes = %v, want %v", got, want)
		}
	}
}

func TestNewRequiresState(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Fatal("expected error without a state ledger")
	}
}

// ---------------------------------------------------------------------------
// State ledger
// ---------------------------------------------------------------------------

func TestStateKeyFormat(t *testing.T) {
	start := mustTime(t, "2026-01-02T10:00:00Z")
	if got := StateKey("evt-1", start, 5); got != "evt-1|2026-01-02T10:00:00Z|5" {
		t.Fatalf("StateKey = %q", got)
	}

	// Non-UTC starts are normalized to UTC so the key is location independent.
	loc := time.FixedZone("PST", -8*3600)
	if got := StateKey("evt-1", start.In(loc), 0); got != "evt-1|2026-01-02T10:00:00Z|0" {
		t.Fatalf("StateKey with zone = %q", got)
	}
}

func TestStatePersistenceRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	start := mustTime(t, "2026-01-02T10:00:00Z")

	s, err := LoadState(path)
	if err != nil {
		t.Fatalf("LoadState: %v", err)
	}
	if err := s.MarkFired("evt-1", start, 5); err != nil {
		t.Fatalf("MarkFired: %v", err)
	}
	if !s.HasFired("evt-1", start, 5) {
		t.Fatal("HasFired should be true after MarkFired")
	}
	if s.HasFired("evt-1", start, 0) {
		t.Fatal("HasFired(0) should be false")
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("state perm = %o, want 600", perm)
	}

	reloaded, err := LoadState(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if !reloaded.HasFired("evt-1", start, 5) {
		t.Fatal("fired marker did not survive a reload")
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]string
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("state.json must be an object of key -> RFC3339: %v", err)
	}
	stamp, ok := decoded["evt-1|2026-01-02T10:00:00Z|5"]
	if !ok {
		t.Fatalf("unexpected keys: %v", decoded)
	}
	if _, err := time.Parse(time.RFC3339, stamp); err != nil {
		t.Fatalf("timestamp %q is not RFC3339: %v", stamp, err)
	}
}

func TestStatePrunesOlderThan48Hours(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	now := mustTime(t, "2026-01-05T12:00:00Z")

	s, err := LoadStateWith(path, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	s.entries = map[string]string{
		"fresh": now.Add(-1 * time.Hour).Format(time.RFC3339),
		"edge":  now.Add(-47 * time.Hour).Format(time.RFC3339),
		"stale": now.Add(-49 * time.Hour).Format(time.RFC3339),
		"old":   now.Add(-30 * 24 * time.Hour).Format(time.RFC3339),
		"bad":   "not-a-timestamp",
	}

	if err := s.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	keys := s.Keys()
	if len(keys) != 2 {
		t.Fatalf("expected 2 keys after pruning, got %v", keys)
	}
	if keys[0] != "edge" || keys[1] != "fresh" {
		t.Fatalf("unexpected keys: %v", keys)
	}

	// Pruning must also survive a round trip through disk.
	reloaded, err := LoadStateWith(path, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Len() != 2 {
		t.Fatalf("reloaded len = %d, want 2", reloaded.Len())
	}
}

func TestStatePruneReturnsCount(t *testing.T) {
	now := mustTime(t, "2026-01-05T12:00:00Z")
	s := NewState(filepath.Join(t.TempDir(), "state.json"))
	s.now = func() time.Time { return now }
	s.entries = map[string]string{
		"a": now.Add(-72 * time.Hour).Format(time.RFC3339),
		"b": now.Format(time.RFC3339),
	}
	if got := s.Prune(); got != 1 {
		t.Fatalf("Prune() = %d, want 1", got)
	}
	if s.Len() != 1 {
		t.Fatalf("Len() = %d, want 1", s.Len())
	}
}

func TestLoadStateMissingAndCorrupt(t *testing.T) {
	dir := t.TempDir()

	s, err := LoadState(filepath.Join(dir, "absent.json"))
	if err != nil {
		t.Fatalf("missing state should not error: %v", err)
	}
	if s.Len() != 0 {
		t.Fatalf("expected empty ledger, got %d", s.Len())
	}

	corrupt := filepath.Join(dir, "corrupt.json")
	if err := os.WriteFile(corrupt, []byte("{{{"), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err = LoadState(corrupt)
	if err != nil {
		t.Fatalf("corrupt state should be tolerated: %v", err)
	}
	if s.Len() != 0 {
		t.Fatalf("expected a fresh ledger, got %d entries", s.Len())
	}

	empty := filepath.Join(dir, "empty.json")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadState(empty); err != nil {
		t.Fatalf("empty state should not error: %v", err)
	}
}

func TestStateMarkFiredKeysIsAtomicPerCall(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s := NewState(path)

	writes := 0
	s.write = func(p string, data []byte, perm os.FileMode) error {
		writes++
		return atomicWrite(p, data, perm)
	}

	if err := s.MarkFiredKeys([]string{"a", "b", "c"}); err != nil {
		t.Fatalf("MarkFiredKeys: %v", err)
	}
	if writes != 1 {
		t.Fatalf("writes = %d, want exactly 1 for a batch", writes)
	}
	if s.Len() != 3 {
		t.Fatalf("Len = %d, want 3", s.Len())
	}
	if err := s.MarkFiredKeys(nil); err != nil {
		t.Fatalf("empty batch should be a no-op: %v", err)
	}
	if writes != 1 {
		t.Fatalf("empty batch must not write, writes = %d", writes)
	}
}

// ---------------------------------------------------------------------------
// Normal progression
// ---------------------------------------------------------------------------

func TestNormalProgression(t *testing.T) {
	d, note, _, state := fixture(t)
	start := mustTime(t, "2026-01-02T10:00:00Z")

	steps := []struct {
		at     string
		offset int // -1 means nothing fires
	}{
		{"2026-01-02T09:54:00Z", -1},
		{"2026-01-02T09:55:00Z", 5},
		{"2026-01-02T09:56:00Z", -1},
		{"2026-01-02T09:59:00Z", -1},
		{"2026-01-02T10:00:00Z", 0},
		{"2026-01-02T10:01:00Z", -1},
		{"2026-01-02T10:05:00Z", -1},
	}

	firedCount := 0
	for _, step := range steps {
		now := mustTime(t, step.at)
		got := d.EvaluateEvents(now)
		if step.offset < 0 {
			if len(got) != 0 {
				t.Fatalf("at %s expected no notification, got %+v", step.at, got)
			}
			continue
		}
		if len(got) != 1 {
			t.Fatalf("at %s expected 1 notification, got %d", step.at, len(got))
		}
		if got[0].OffsetMinutes != step.offset {
			t.Fatalf("at %s fired offset %d, want %d", step.at, got[0].OffsetMinutes, step.offset)
		}
		firedCount++
	}

	if firedCount != 2 {
		t.Fatalf("fired %d notifications, want 2", firedCount)
	}
	if len(note.Notes()) != 2 {
		t.Fatalf("notifier saw %d notifications, want 2", len(note.Notes()))
	}

	// Both reminders are recorded, and the 5m one is not replayed later.
	if !state.HasFired("evt-1", start, 5) || !state.HasFired("evt-1", start, 0) {
		t.Fatalf("state keys = %v", state.Keys())
	}
}

func TestNormalProgressionNotificationCopy(t *testing.T) {
	d, note, _, _ := fixture(t)

	d.EvaluateEvents(mustTime(t, "2026-01-02T09:55:00Z"))
	d.EvaluateEvents(mustTime(t, "2026-01-02T10:00:00Z"))

	notes := note.Notes()
	if len(notes) != 2 {
		t.Fatalf("got %d notifications", len(notes))
	}

	warn := notes[0]
	if warn.Title != "Standup" {
		t.Errorf("Title = %q", warn.Title)
	}
	if !strings.HasPrefix(warn.Subtitle, "Starting in 5 minutes (") {
		t.Errorf("5m Subtitle = %q", warn.Subtitle)
	}
	if warn.Message != "Click to join meeting (meet.google.com)" {
		t.Errorf("5m Message = %q", warn.Message)
	}
	if warn.OpenURL != "https://meet.google.com/abc-defg-hij" {
		t.Errorf("OpenURL = %q", warn.OpenURL)
	}
	if warn.Sound != "Glass" {
		t.Errorf("Sound = %q", warn.Sound)
	}
	if warn.GroupID != "gcal-alerts-evt-1" {
		t.Errorf("GroupID = %q", warn.GroupID)
	}

	now := notes[1]
	if !strings.HasPrefix(now.Subtitle, "Starting now (") {
		t.Errorf("at-start Subtitle = %q", now.Subtitle)
	}
	if now.GroupID != warn.GroupID {
		t.Errorf("both notifications must share a group so the banner is replaced")
	}
}

func TestSecondEvaluationAtSameSecondIsDeduplicated(t *testing.T) {
	d, note, _, _ := fixture(t)
	now := mustTime(t, "2026-01-02T10:00:00Z")

	if got := d.EvaluateEvents(now); len(got) != 1 {
		t.Fatalf("first pass fired %d", len(got))
	}
	if got := d.EvaluateEvents(now); len(got) != 0 {
		t.Fatalf("second pass fired %d, want 0", len(got))
	}
	if len(note.Notes()) != 1 {
		t.Fatalf("notifier saw %d, want 1", len(note.Notes()))
	}
}

func TestStateSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.json")

	notifier := &recordingNotifier{}
	newDaemon := func() *Daemon {
		state, err := LoadState(statePath)
		if err != nil {
			t.Fatal(err)
		}
		d, err := New(Options{
			Config: Config{
				ReminderMinutes: []int{5, 0},
				PollInterval:    time.Hour,
				TickInterval:    15 * time.Second,
				GraceWindow:     10 * time.Minute,
				Sound:           "Glass",
			},
			Notifier: notifier,
			State:    state,
			Now:      func() time.Time { return mustTime(t, "2026-01-02T10:00:00Z") },
			Logf:     func(string, ...any) {},
		})
		if err != nil {
			t.Fatal(err)
		}
		d.SetEvents([]calendar.Event{{
			ID:    "evt-1",
			Title: "Standup",
			Start: mustTime(t, "2026-01-02T10:00:00Z"),
			End:   mustTime(t, "2026-01-02T10:30:00Z"),
		}})
		return d
	}

	first := newDaemon()
	if got := first.EvaluateEvents(mustTime(t, "2026-01-02T09:55:00Z")); len(got) != 1 {
		t.Fatalf("first run fired %d", len(got))
	}

	// Restart: the 5m reminder must not fire again.
	second := newDaemon()
	if got := second.EvaluateEvents(mustTime(t, "2026-01-02T09:56:00Z")); len(got) != 0 {
		t.Fatalf("restart re-fired %+v", got)
	}
	if got := second.EvaluateEvents(mustTime(t, "2026-01-02T10:00:00Z")); len(got) != 1 {
		t.Fatalf("at-start reminder should still fire after restart, got %d", len(got))
	}
}

// ---------------------------------------------------------------------------
// Sleep / wake coalescing
// ---------------------------------------------------------------------------

func TestSleepWakeCoalescing(t *testing.T) {
	d, note, _, state := fixture(t)
	start := mustTime(t, "2026-01-02T10:00:00Z")

	// Asleep at 09:50 (T-10m): nothing due yet.
	if got := d.EvaluateEvents(mustTime(t, "2026-01-02T09:50:00Z")); len(got) != 0 {
		t.Fatalf("T-10m fired %+v", got)
	}

	// Wake up at 10:02 (T+2m): both the 5m and 0m reminders are overdue.
	got := d.EvaluateEvents(mustTime(t, "2026-01-02T10:02:00Z"))
	if len(got) != 1 {
		t.Fatalf("expected exactly one coalesced notification, got %d", len(got))
	}
	if got[0].OffsetMinutes != 0 {
		t.Fatalf("coalesced offset = %d, want 0 (most urgent)", got[0].OffsetMinutes)
	}
	if !strings.HasPrefix(got[0].Notification.Subtitle, "Started 2m ago (") {
		t.Fatalf("Subtitle = %q", got[0].Notification.Subtitle)
	}

	// Both reminders are marked so the stale 5m banner can never appear.
	if !state.HasFired("evt-1", start, 5) {
		t.Error("5m reminder should be marked fired")
	}
	if !state.HasFired("evt-1", start, 0) {
		t.Error("0m reminder should be marked fired")
	}
	if len(note.Notes()) != 1 {
		t.Fatalf("notifier saw %d notifications, want 1", len(note.Notes()))
	}

	// A later tick must stay silent.
	if later := d.EvaluateEvents(mustTime(t, "2026-01-02T10:05:00Z")); len(later) != 0 {
		t.Fatalf("post-wake tick fired %+v", later)
	}
}

func TestSleepWakeOnlyFiveMinuteReminderDue(t *testing.T) {
	// Waking at T, the 5m reminder is due but the 0m reminder is not yet.
	d, _, _, state := fixture(t)
	start := mustTime(t, "2026-01-02T10:00:00Z")

	got := d.EvaluateEvents(mustTime(t, "2026-01-02T09:57:00Z"))
	if len(got) != 1 || got[0].OffsetMinutes != 5 {
		t.Fatalf("got %+v, want the 5m reminder", got)
	}
	if state.HasFired("evt-1", start, 0) {
		t.Fatal("the 0m reminder must not be marked fired yet")
	}

	if next := d.EvaluateEvents(mustTime(t, "2026-01-02T10:00:00Z")); len(next) != 1 || next[0].OffsetMinutes != 0 {
		t.Fatalf("0m reminder failed to fire: %+v", next)
	}
}

func TestPastGraceWindowFiresNothing(t *testing.T) {
	d, note, _, state := fixture(t)

	// Asleep at T-10m, wake at T+15m: outside the 10m grace window.
	if got := d.EvaluateEvents(mustTime(t, "2026-01-02T09:50:00Z")); len(got) != 0 {
		t.Fatalf("T-10m fired %+v", got)
	}
	if got := d.EvaluateEvents(mustTime(t, "2026-01-02T10:15:00Z")); len(got) != 0 {
		t.Fatalf("T+15m fired %+v, want nothing", got)
	}
	if len(note.Notes()) != 0 {
		t.Fatalf("notifier saw %d notifications", len(note.Notes()))
	}
	if state.Len() != 0 {
		t.Fatalf("state should stay empty, got %v", state.Keys())
	}
}

func TestEventEndedFiresNothing(t *testing.T) {
	d, _, _, _ := fixture(t, func(o *Options) {
		o.Config.GraceWindow = time.Hour // grace window alone is not enough
	})
	// Event runs 10:00-10:30; at 10:31 it is over.
	if got := d.EvaluateEvents(mustTime(t, "2026-01-02T10:31:00Z")); len(got) != 0 {
		t.Fatalf("ended event fired %+v", got)
	}
}

func TestGraceWindowBoundary(t *testing.T) {
	d, _, _, _ := fixture(t)
	// Exactly at start+10m is still allowed (now.After is strict).
	if got := d.EvaluateEvents(mustTime(t, "2026-01-02T10:10:00Z")); len(got) != 1 {
		t.Fatalf("boundary fired %d, want 1", len(got))
	}

	// One second past is not.
	d2, _, _, _ := fixture(t)
	if got := d2.EvaluateEvents(mustTime(t, "2026-01-02T10:10:01Z")); len(got) != 0 {
		t.Fatalf("past boundary fired %d, want 0", len(got))
	}
}

// ---------------------------------------------------------------------------
// Rescheduling
// ---------------------------------------------------------------------------

func TestRescheduledEventFiresAgain(t *testing.T) {
	d, note, _, state := fixture(t)

	// First occurrence: 10:00.
	if got := d.EvaluateEvents(mustTime(t, "2026-01-02T09:55:00Z")); len(got) != 1 {
		t.Fatalf("original 5m reminder fired %d", len(got))
	}
	if got := d.EvaluateEvents(mustTime(t, "2026-01-02T10:00:00Z")); len(got) != 1 {
		t.Fatalf("original 0m reminder fired %d", len(got))
	}

	// The meeting is rescheduled to 11:00. Same event ID, new start time.
	d.SetEvents([]calendar.Event{{
		ID:         "evt-1",
		Title:      "Standup",
		Start:      mustTime(t, "2026-01-02T11:00:00Z"),
		End:        mustTime(t, "2026-01-02T11:30:00Z"),
		MeetingURL: "https://meet.google.com/abc-defg-hij",
	}})

	if got := d.EvaluateEvents(mustTime(t, "2026-01-02T10:55:00Z")); len(got) != 1 || got[0].OffsetMinutes != 5 {
		t.Fatalf("rescheduled 5m reminder: %+v", got)
	}
	if got := d.EvaluateEvents(mustTime(t, "2026-01-02T11:00:00Z")); len(got) != 1 || got[0].OffsetMinutes != 0 {
		t.Fatalf("rescheduled 0m reminder: %+v", got)
	}
	if len(note.Notes()) != 4 {
		t.Fatalf("notifier saw %d notifications, want 4", len(note.Notes()))
	}
	if state.Len() != 4 {
		t.Fatalf("state keys = %v, want 4 distinct keys", state.Keys())
	}
}

func TestRecurringOccurrencesHaveDistinctKeys(t *testing.T) {
	d, _, _, state := fixture(t)

	occurrence := func(day string) calendar.Event {
		return calendar.Event{
			ID:    "recurring-1",
			Title: "Daily standup",
			Start: mustTime(t, day+"T10:00:00Z"),
			End:   mustTime(t, day+"T10:15:00Z"),
		}
	}

	d.SetEvents([]calendar.Event{occurrence("2026-01-02")})
	if got := d.EvaluateEvents(mustTime(t, "2026-01-02T10:00:00Z")); len(got) != 1 {
		t.Fatalf("day 1 fired %d", len(got))
	}

	d.SetEvents([]calendar.Event{occurrence("2026-01-03")})
	if got := d.EvaluateEvents(mustTime(t, "2026-01-03T10:00:00Z")); len(got) != 1 {
		t.Fatalf("day 2 fired %d", len(got))
	}
	// Each occurrence records its own 5m and 0m keys: 2 occurrences x 2 reminders.
	if state.Len() != 4 {
		t.Fatalf("state keys = %v, want 4", state.Keys())
	}
	for _, day := range []string{"2026-01-02", "2026-01-03"} {
		for _, off := range []int{5, 0} {
			start := mustTime(t, day+"T10:00:00Z")
			if !state.HasFired("recurring-1", start, off) {
				t.Errorf("missing key for %s offset %d", day, off)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Filtering edge cases inside the evaluator
// ---------------------------------------------------------------------------

func TestEvaluateSkipsZeroValueEvents(t *testing.T) {
	d, _, _, _ := fixture(t)
	d.SetEvents([]calendar.Event{{Title: "no ID"}, {ID: "no-start", Title: "no start"}})
	if got := d.EvaluateEvents(mustTime(t, "2026-01-02T10:00:00Z")); len(got) != 0 {
		t.Fatalf("fired %+v", got)
	}
}

func TestEvaluateHandlesEmptyCache(t *testing.T) {
	d, _, _, _ := fixture(t)
	d.SetEvents(nil)
	if got := d.EvaluateEvents(mustTime(t, "2026-01-02T10:00:00Z")); len(got) != 0 {
		t.Fatalf("fired %+v", got)
	}
}

func TestEvaluateMultipleEvents(t *testing.T) {
	d, note, _, _ := fixture(t)
	d.SetEvents([]calendar.Event{
		{ID: "a", Title: "A", Start: mustTime(t, "2026-01-02T10:00:00Z"), End: mustTime(t, "2026-01-02T10:30:00Z")},
		{ID: "b", Title: "B", Start: mustTime(t, "2026-01-02T10:00:00Z"), End: mustTime(t, "2026-01-02T10:30:00Z")},
		{ID: "c", Title: "C", Start: mustTime(t, "2026-01-02T12:00:00Z"), End: mustTime(t, "2026-01-02T13:00:00Z")},
	})

	got := d.EvaluateEvents(mustTime(t, "2026-01-02T10:00:00Z"))
	if len(got) != 2 {
		t.Fatalf("fired %d notifications, want 2 (a and b)", len(got))
	}
	ids := []string{note.Notes()[0].Title, note.Notes()[1].Title}
	if ids[0] != "A" || ids[1] != "B" {
		t.Fatalf("titles = %v", ids)
	}
}

func TestEvaluateMultipleReminderOffsetsCoalesceToMostUrgent(t *testing.T) {
	d, _, _, state := fixture(t, func(o *Options) {
		o.Config.ReminderMinutes = []int{30, 10, 5, 0}
	})
	start := mustTime(t, "2026-01-02T10:00:00Z")

	// Wake at 09:55: 30m, 10m and 5m are all overdue.
	got := d.EvaluateEvents(mustTime(t, "2026-01-02T09:55:00Z"))
	if len(got) != 1 || got[0].OffsetMinutes != 5 {
		t.Fatalf("got %+v, want only the 5m reminder", got)
	}
	for _, off := range []int{30, 10, 5} {
		if !state.HasFired("evt-1", start, off) {
			t.Errorf("%dm reminder should be marked fired", off)
		}
	}
	if state.HasFired("evt-1", start, 0) {
		t.Error("0m reminder must remain unfired")
	}
}

// ---------------------------------------------------------------------------
// Notification rendering
// ---------------------------------------------------------------------------

func TestBuildNotification(t *testing.T) {
	start := mustTime(t, "2026-01-02T10:00:00Z")
	ev := calendar.Event{
		ID:         "evt-9",
		Title:      "Design review",
		Start:      start,
		End:        start.Add(time.Hour),
		MeetingURL: "https://zoom.us/j/123456",
		HtmlLink:   "https://calendar.google.com/event?eid=9",
	}

	tests := []struct {
		name       string
		offset     int
		now        time.Time
		wantSub    string
		wantMsg    string
		wantOpenAt string
	}{
		{
			name:       "five minute warning",
			offset:     5,
			now:        start.Add(-5 * time.Minute),
			wantSub:    "Starting in 5 minutes (",
			wantMsg:    "Click to join meeting (zoom.us)",
			wantOpenAt: "https://zoom.us/j/123456",
		},
		{
			name:       "one minute warning uses singular",
			offset:     1,
			now:        start.Add(-time.Minute),
			wantSub:    "Starting in 1 minute (",
			wantMsg:    "Click to join meeting (zoom.us)",
			wantOpenAt: "https://zoom.us/j/123456",
		},
		{
			name:       "at start",
			offset:     0,
			now:        start,
			wantSub:    "Starting now (",
			wantMsg:    "Click to join meeting (zoom.us)",
			wantOpenAt: "https://zoom.us/j/123456",
		},
		{
			name:       "late wake shows elapsed minutes",
			offset:     0,
			now:        start.Add(3*time.Minute + 20*time.Second),
			wantSub:    "Started 3m ago (",
			wantMsg:    "Click to join meeting (zoom.us)",
			wantOpenAt: "https://zoom.us/j/123456",
		},
		{
			name:       "sub-minute lateness still says starting now",
			offset:     0,
			now:        start.Add(30 * time.Second),
			wantSub:    "Starting now (",
			wantMsg:    "Click to join meeting (zoom.us)",
			wantOpenAt: "https://zoom.us/j/123456",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := BuildNotification(ev, tc.now, "Glass")
			if got.Title != "Design review" {
				t.Errorf("Title = %q", got.Title)
			}
			if !strings.HasPrefix(got.Subtitle, tc.wantSub) {
				t.Errorf("Subtitle = %q, want prefix %q", got.Subtitle, tc.wantSub)
			}
			if got.Message != tc.wantMsg {
				t.Errorf("Message = %q, want %q", got.Message, tc.wantMsg)
			}
			if got.OpenURL != tc.wantOpenAt {
				t.Errorf("OpenURL = %q", got.OpenURL)
			}
			if got.GroupID != "gcal-alerts-evt-9" {
				t.Errorf("GroupID = %q", got.GroupID)
			}
			if got.Sound != "Glass" {
				t.Errorf("Sound = %q", got.Sound)
			}
		})
	}
}

func TestBuildNotificationHtmlLinkFallback(t *testing.T) {
	start := mustTime(t, "2026-01-02T10:00:00Z")
	ev := calendar.Event{
		ID:         "evt-10",
		Title:      "1:1",
		Start:      start,
		End:        start.Add(30 * time.Minute),
		MeetingURL: "https://calendar.google.com/event?eid=10",
		HtmlLink:   "https://calendar.google.com/event?eid=10",
	}
	got := BuildNotification(ev, start, "Glass")
	if got.Message != "Click to open in Google Calendar" {
		t.Fatalf("Message = %q", got.Message)
	}

	empty := calendar.Event{ID: "x", Title: "No link", Start: start, End: start.Add(time.Hour)}
	if msg := BuildNotification(empty, start, "Glass").Message; msg != "Click to open in Google Calendar" {
		t.Fatalf("Message for empty link = %q", msg)
	}
}

func TestBuildNotificationLocalTime(t *testing.T) {
	start := time.Date(2026, 1, 2, 10, 0, 0, 0, time.Local)
	ev := calendar.Event{ID: "x", Title: "T", Start: start, End: start.Add(time.Hour)}

	got := BuildNotification(ev, start, "Glass")
	if !strings.Contains(got.Subtitle, "10:00 AM") {
		t.Fatalf("Subtitle should use the local clock, got %q", got.Subtitle)
	}
}

// ---------------------------------------------------------------------------
// Notifier failures must not poison the ledger
// ---------------------------------------------------------------------------

func TestNotifyFailureDoesNotMarkFired(t *testing.T) {
	d, note, _, state := fixture(t)
	note.SetErr(errors.New("notification daemon unavailable"))

	if got := d.EvaluateEvents(mustTime(t, "2026-01-02T10:00:00Z")); len(got) != 0 {
		t.Fatalf("failed notification should not be reported as fired: %+v", got)
	}
	if state.HasFired("evt-1", mustTime(t, "2026-01-02T10:00:00Z"), 0) {
		t.Fatal("failed notification must not be marked fired")
	}

	// Once the notifier recovers the reminder is delivered.
	note.SetErr(nil)
	if got := d.EvaluateEvents(mustTime(t, "2026-01-02T10:00:00Z")); len(got) != 1 {
		t.Fatalf("retry fired %d, want 1", len(got))
	}
}

// ---------------------------------------------------------------------------
// Sync + auth failure alerting
// ---------------------------------------------------------------------------

func TestSyncReplacesCache(t *testing.T) {
	d, _, fetch, _ := fixture(t)
	fetch.setEvents([]calendar.Event{{
		ID:    "evt-2",
		Title: "Fetched",
		Start: mustTime(t, "2026-01-02T11:00:00Z"),
		End:   mustTime(t, "2026-01-02T12:00:00Z"),
	}})

	if err := d.Sync(context.Background()); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	events := d.Events()
	if len(events) != 1 || events[0].ID != "evt-2" {
		t.Fatalf("cache = %+v", events)
	}
	if d.LastSync().IsZero() {
		t.Fatal("LastSync should be set")
	}
}

func TestSyncNonAuthErrorKeepsCache(t *testing.T) {
	d, _, fetch, _ := fixture(t)
	before := d.Events()
	fetch.setErr(errors.New("network unreachable"))

	if err := d.Sync(context.Background()); err == nil {
		t.Fatal("expected sync error")
	}
	if len(d.Events()) != len(before) {
		t.Fatal("cache should be untouched on a transient failure")
	}
}

func TestSyncAuthErrorAlertsAndThrottles(t *testing.T) {
	now := mustTime(t, "2026-01-02T10:00:00Z")
	var clockMu sync.Mutex
	current := now

	d, note, fetch, _ := fixture(t, func(o *Options) {
		o.Config.AuthAlertInterval = 4 * time.Hour
		o.Now = func() time.Time {
			clockMu.Lock()
			defer clockMu.Unlock()
			return current
		}
	})
	fetch.setErr(&oauth2.RetrieveError{ErrorCode: "invalid_grant"})

	if err := d.Sync(context.Background()); err == nil {
		t.Fatal("expected sync error")
	}
	notes := note.Notes()
	if len(notes) != 1 {
		t.Fatalf("got %d alerts, want 1", len(notes))
	}
	alert := notes[0]
	if alert.Title != "gcal-alerts: Calendar Auth Expired" {
		t.Errorf("Title = %q", alert.Title)
	}
	if alert.Subtitle != "Action Required" {
		t.Errorf("Subtitle = %q", alert.Subtitle)
	}
	if !strings.Contains(alert.Message, "gcal-alerts auth login") {
		t.Errorf("Message = %q", alert.Message)
	}

	// Within the throttle window: no second alert.
	clockMu.Lock()
	current = now.Add(3 * time.Hour)
	clockMu.Unlock()
	if err := d.Sync(context.Background()); err == nil {
		t.Fatal("expected sync error")
	}
	if got := len(note.Notes()); got != 1 {
		t.Fatalf("throttle failed: %d alerts", got)
	}

	// After 4 hours: alert again.
	clockMu.Lock()
	current = now.Add(4*time.Hour + time.Second)
	clockMu.Unlock()
	if err := d.Sync(context.Background()); err == nil {
		t.Fatal("expected sync error")
	}
	if got := len(note.Notes()); got != 2 {
		t.Fatalf("expected a second alert after the throttle window, got %d", got)
	}
}

func TestSyncGoogleapiUnauthorizedAlerts(t *testing.T) {
	d, note, fetch, _ := fixture(t)
	fetch.setErr(&googleapi.Error{Code: 401, Message: "Invalid Credentials"})

	if err := d.Sync(context.Background()); err == nil {
		t.Fatal("expected sync error")
	}
	if len(note.Notes()) != 1 {
		t.Fatalf("got %d alerts, want 1", len(note.Notes()))
	}
}

func TestSyncNonAuthErrorDoesNotAlert(t *testing.T) {
	d, note, fetch, _ := fixture(t)
	fetch.setErr(errors.New("temporary DNS failure"))

	if err := d.Sync(context.Background()); err == nil {
		t.Fatal("expected sync error")
	}
	if len(note.Notes()) != 0 {
		t.Fatalf("unexpected alerts: %+v", note.Notes())
	}
}

func TestSyncWithoutFetcher(t *testing.T) {
	d, err := New(Options{State: NewState(filepath.Join(t.TempDir(), "s.json"))})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Sync(context.Background()); err == nil {
		t.Fatal("expected error without a fetcher")
	}
}

// ---------------------------------------------------------------------------
// Tick: sleep/wake detection and catch-up sync
// ---------------------------------------------------------------------------

func TestTickEvaluatesCachedEventsBeforeSyncing(t *testing.T) {
	fetchOrder := 0
	var order []string

	d, note, fetch, _ := fixture(t, func(o *Options) {
		o.Config.PollInterval = time.Minute
	})

	// Wrap the fetcher to record ordering relative to notifications.
	wrapped := &orderedFetcher{inner: fetch, onFetch: func() { order = append(order, "sync") }}
	d.fetcher = wrapped

	// A notification recorded before the sync proves evaluation ran first.
	d.notifyFn = func(_ context.Context, n notify.Notification) error {
		_ = fetchOrder
		if len(order) == 0 {
			order = append(order, "notify")
		}
		return note.Notify(context.Background(), n)
	}

	d.Tick(context.Background(), mustTime(t, "2026-01-02T10:00:00Z"))
	if len(order) < 1 || order[0] != "notify" {
		t.Fatalf("order = %v, want the notification to come before the sync", order)
	}
	if wrapped.calls == 0 {
		t.Fatal("a catch-up sync should have run (no prior sync)")
	}
}

type orderedFetcher struct {
	inner   *fakeFetcher
	onFetch func()
	calls   int
}

func (o *orderedFetcher) FetchUpcoming(ctx context.Context, id string) ([]calendar.Event, error) {
	o.calls++
	o.onFetch()
	return o.inner.FetchUpcoming(ctx, id)
}

func TestTickDetectsSleepGap(t *testing.T) {
	d, _, fetch, _ := fixture(t, func(o *Options) {
		o.Config.PollInterval = 24 * time.Hour // only the sleep gap should trigger a sync
		o.Config.TickInterval = 15 * time.Second
	})

	// Prime lastTick.
	d.Tick(context.Background(), mustTime(t, "2026-01-02T09:00:00Z"))
	baseline := fetch.Calls()

	// A 15-second gap must not trigger a catch-up sync.
	d.Tick(context.Background(), mustTime(t, "2026-01-02T09:00:15Z"))
	if fetch.Calls() != baseline {
		t.Fatalf("normal tick should not sync; calls went %d -> %d", baseline, fetch.Calls())
	}

	// A 10-minute gap (laptop asleep) must.
	d.Tick(context.Background(), mustTime(t, "2026-01-02T09:10:00Z"))
	if fetch.Calls() <= baseline {
		t.Fatal("sleep gap should trigger a catch-up sync")
	}
}

func TestTickSyncsWhenPollIntervalElapsed(t *testing.T) {
	d, _, fetch, _ := fixture(t, func(o *Options) {
		o.Config.PollInterval = time.Minute
	})

	d.Tick(context.Background(), mustTime(t, "2026-01-02T09:00:00Z")) // initial sync
	after := fetch.Calls()

	d.Tick(context.Background(), mustTime(t, "2026-01-02T09:00:15Z")) // too soon
	if fetch.Calls() != after {
		t.Fatalf("unexpected sync: %d -> %d", after, fetch.Calls())
	}

	d.Tick(context.Background(), mustTime(t, "2026-01-02T09:02:00Z")) // interval elapsed
	if fetch.Calls() <= after {
		t.Fatal("expected a sync once the poll interval elapsed")
	}
}

func TestTickFiresForMeetingAddedWhileAsleep(t *testing.T) {
	d, note, fetch, _ := fixture(t, func(o *Options) {
		o.Config.PollInterval = time.Hour
		o.Config.TickInterval = 15 * time.Second
	})
	d.SetEvents(nil)
	fetch.setEvents(nil)

	// Prime the tick clock, then simulate waking up with a brand-new meeting
	// that is already inside its grace window.
	d.Tick(context.Background(), mustTime(t, "2026-01-02T09:40:00Z"))
	fetch.setEvents([]calendar.Event{{
		ID:    "evt-new",
		Title: "Late addition",
		Start: mustTime(t, "2026-01-02T09:58:00Z"),
		End:   mustTime(t, "2026-01-02T10:30:00Z"),
	}})

	d.Tick(context.Background(), mustTime(t, "2026-01-02T10:00:00Z"))
	if len(note.Notes()) != 1 {
		t.Fatalf("got %d notifications, want 1 for the newly discovered meeting", len(note.Notes()))
	}
	if note.Notes()[0].Title != "Late addition" {
		t.Fatalf("notification = %+v", note.Notes()[0])
	}
}

// ---------------------------------------------------------------------------
// Run loop
// ---------------------------------------------------------------------------

func TestRunExitsOnContextCancel(t *testing.T) {
	d, _, fetch, _ := fixture(t, func(o *Options) {
		o.Config.PollInterval = time.Hour
		o.Config.TickInterval = 10 * time.Millisecond
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()

	// Give the loop a moment to perform its initial sync + evaluate.
	deadline := time.After(2 * time.Second)
	for fetch.Calls() == 0 {
		select {
		case <-deadline:
			t.Fatal("initial sync never ran")
		case <-time.After(5 * time.Millisecond):
		}
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not exit after cancel")
	}
}

func TestRunStartupEvaluatesImmediately(t *testing.T) {
	d, note, _, _ := fixture(t, func(o *Options) {
		o.Config.TickInterval = time.Hour
		o.Now = func() time.Time { return mustTime(t, "2026-01-02T10:00:00Z") }
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()

	deadline := time.After(2 * time.Second)
	for len(note.Notes()) == 0 {
		select {
		case <-deadline:
			cancel()
			<-done
			t.Fatal("startup evaluation did not fire the due reminder")
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	<-done
}

// ---------------------------------------------------------------------------
// Misc
// ---------------------------------------------------------------------------

func TestDescribe(t *testing.T) {
	got := Describe(Config{
		CalendarID:      "work@example.com",
		ReminderMinutes: []int{10, 0},
		Sound:           "Ping",
	})
	want := "calendar=work@example.com reminders=10m,0m sound=Ping"
	if got != want {
		t.Fatalf("Describe = %q, want %q", got, want)
	}
}

func TestDueOffsets(t *testing.T) {
	start := mustTime(t, "2026-01-02T10:00:00Z")
	ev := calendar.Event{Start: start}

	got := dueOffsets(ev, start.Add(-6*time.Minute), []int{5, 0})
	if len(got) != 0 {
		t.Fatalf("T-6m due = %v", got)
	}

	got = dueOffsets(ev, start.Add(-5*time.Minute), []int{5, 0})
	if len(got) != 1 || got[0] != 5 {
		t.Fatalf("T-5m due = %v", got)
	}

	got = dueOffsets(ev, start, []int{5, 0})
	if len(got) != 2 || got[0] != 5 || got[1] != 0 {
		t.Fatalf("T-0m due = %v", got)
	}

	got = dueOffsets(ev, start.Add(time.Hour), []int{5, 0})
	if len(got) != 2 {
		t.Fatalf("T+60m due = %v", got)
	}
}

func TestEventsReturnsCopy(t *testing.T) {
	d, _, _, _ := fixture(t)
	events := d.Events()
	events[0].Title = "mutated"
	if d.Events()[0].Title == "mutated" {
		t.Fatal("Events() must return a defensive copy")
	}
}

func TestMarkFiredKeysPreservesFirstTimestamp(t *testing.T) {
	s := NewState(filepath.Join(t.TempDir(), "state.json"))
	first := mustTime(t, "2026-01-02T09:55:00Z")
	third := mustTime(t, "2026-01-02T09:56:00Z")

	s.now = func() time.Time { return first }
	if err := s.MarkFiredKeys([]string{"evt-1|start|5"}); err != nil {
		t.Fatal(err)
	}

	// Coalescing later re-marks the 5m key together with the 0m key.
	s.now = func() time.Time { return third }
	if err := s.MarkFiredKeys([]string{"evt-1|start|5", "evt-1|start|0"}); err != nil {
		t.Fatal(err)
	}

	if got := s.entries["evt-1|start|5"]; got != first.UTC().Format(time.RFC3339) {
		t.Fatalf("5m timestamp = %q, want the original %q", got, first.UTC().Format(time.RFC3339))
	}
	if got := s.entries["evt-1|start|0"]; got != third.UTC().Format(time.RFC3339) {
		t.Fatalf("0m timestamp = %q, want %q", got, third.UTC().Format(time.RFC3339))
	}
}

// A reminder discovered late must describe the real time remaining, not the
// configured offset (regression: 5m reminder firing at T-29s said "5 minutes").
func TestLateDiscoveryUsesAccurateCopy(t *testing.T) {
	d, note, _, _ := fixture(t, func(o *Options) {
		// Keep the 0m reminder far enough away that the deferral rule does not
		// kick in, so we can inspect the 5m copy.
		o.Config.ReminderMinutes = []int{10, 5}
	})

	// Fired at T-3m although it is a "5 minute" reminder.
	got := d.EvaluateEvents(mustTime(t, "2026-01-02T09:57:00Z"))
	if len(got) != 1 || got[0].OffsetMinutes != 5 {
		t.Fatalf("got %+v, want the 5m reminder", got)
	}
	if !strings.HasPrefix(got[0].Notification.Subtitle, "Starting in 3 minutes (") {
		t.Fatalf("Subtitle = %q, want an accurate 3-minute warning", got[0].Notification.Subtitle)
	}
	if len(note.Notes()) != 1 {
		t.Fatalf("notifier saw %d", len(note.Notes()))
	}
}

// Discovering an event seconds before it starts must produce a single alert,
// not a "5 minutes" one followed by a "starting now" one 30s later.
func TestLateDiscoveryDefersToImminentReminder(t *testing.T) {
	d, note, _, state := fixture(t)
	start := mustTime(t, "2026-01-02T10:00:00Z")

	// 29 seconds before the start: the 5m reminder is long overdue, the 0m one
	// is due in 29s (inside CoalesceWindow).
	if got := d.EvaluateEvents(mustTime(t, "2026-01-02T09:59:31Z")); len(got) != 0 {
		t.Fatalf("expected the late reminder to be deferred, got %+v", got)
	}
	if len(note.Notes()) != 0 {
		t.Fatalf("nothing should have been sent yet, got %d", len(note.Notes()))
	}
	if state.Len() != 0 {
		t.Fatalf("deferred reminder must not be marked fired: %v", state.Keys())
	}

	// At the start only the urgent one fires, and both are marked.
	got := d.EvaluateEvents(start.Add(time.Second))
	if len(got) != 1 || got[0].OffsetMinutes != 0 {
		t.Fatalf("got %+v, want exactly the 0m reminder", got)
	}
	if !strings.HasPrefix(got[0].Notification.Subtitle, "Starting now (") {
		t.Fatalf("Subtitle = %q", got[0].Notification.Subtitle)
	}
	if len(note.Notes()) != 1 {
		t.Fatalf("notifier saw %d notifications, want 1", len(note.Notes()))
	}
	for _, off := range []int{5, 0} {
		if !state.HasFired("evt-1", start, off) {
			t.Errorf("%dm reminder should be marked fired", off)
		}
	}
}

func TestLateDiscoveryDoesNotDeferWhenGapIsLarge(t *testing.T) {
	d, _, _, state := fixture(t)
	start := mustTime(t, "2026-01-02T10:00:00Z")

	// 90 seconds before start: outside CoalesceWindow, so the 5m reminder fires.
	if got := d.EvaluateEvents(mustTime(t, "2026-01-02T09:58:30Z")); len(got) != 1 || got[0].OffsetMinutes != 5 {
		t.Fatalf("got %+v, want the 5m reminder", got)
	}
	if state.HasFired("evt-1", start, 0) {
		t.Fatal("0m reminder must stay unfired")
	}
}

func TestImminentMoreUrgent(t *testing.T) {
	d, _, _, _ := fixture(t, func(o *Options) {
		o.Config.ReminderMinutes = []int{30, 10, 5, 0}
	})
	start := mustTime(t, "2026-01-02T10:00:00Z")

	// 5m chosen, 0m due in 30s -> the next more urgent offset is 0.
	ev := calendar.Event{ID: "x", Start: start}
	if got := d.imminentMoreUrgent(ev, 5, start.Add(-30*time.Second)); got == nil || *got != 0 {
		t.Fatalf("imminentMoreUrgent = %v, want 0", got)
	}

	// 10m chosen, 5m due in 20s -> picks the nearest more urgent (5), not 0.
	if got := d.imminentMoreUrgent(ev, 10, start.Add(-5*time.Minute-20*time.Second)); got == nil || *got != 5 {
		t.Fatalf("imminentMoreUrgent = %v, want 5", got)
	}

	// Too far away -> no deferral.
	if got := d.imminentMoreUrgent(ev, 5, start.Add(-3*time.Minute)); got != nil {
		t.Fatalf("imminentMoreUrgent = %v, want nil", *got)
	}

	// Already the most urgent offset -> no deferral.
	if got := d.imminentMoreUrgent(ev, 0, start); got != nil {
		t.Fatalf("imminentMoreUrgent = %v, want nil", *got)
	}
}

func TestNotificationCopyRounding(t *testing.T) {
	start := mustTime(t, "2026-01-02T10:00:00Z")
	ev := calendar.Event{ID: "x", Title: "T", Start: start, End: start.Add(time.Hour)}

	tests := []struct {
		name string
		now  time.Time
		want string
	}{
		{"exactly 10m", start.Add(-10 * time.Minute), "Starting in 10 minutes ("},
		{"9m31s rounds to 10m", start.Add(-9*time.Minute - 31*time.Second), "Starting in 10 minutes ("},
		{"9m29s rounds to 9m", start.Add(-9*time.Minute - 29*time.Second), "Starting in 9 minutes ("},
		{"2m", start.Add(-2 * time.Minute), "Starting in 2 minutes ("},
		{"59s", start.Add(-59 * time.Second), "Starting now ("},
		{"1m", start.Add(-time.Minute), "Starting in 1 minute ("},
		{"running late 90s", start.Add(90 * time.Second), "Started 1m ago ("},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := BuildNotification(ev, tc.now, "Glass")
			if !strings.HasPrefix(got.Subtitle, tc.want) {
				t.Fatalf("Subtitle = %q, want prefix %q", got.Subtitle, tc.want)
			}
		})
	}
}
