// Package daemon runs the notification scheduler: a slow Google Calendar sync
// paired with a fast local evaluation ticker, sleep/wake coalescing, and a
// persistent deduplication ledger.
package daemon

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/blewjy/gcal-alerts/internal/auth"
	"github.com/blewjy/gcal-alerts/internal/calendar"
	"github.com/blewjy/gcal-alerts/internal/notify"
)

// Default timings. Config in the daemon is authoritative; these are the
// fallbacks used when a field is zero.
const (
	DefaultPollInterval = 5 * time.Minute
	DefaultTickInterval = 15 * time.Second
	DefaultGraceWindow  = 10 * time.Minute
	// DefaultAuthAlertInterval throttles "please re-authenticate" notifications.
	DefaultAuthAlertInterval = 4 * time.Hour
	// CoalesceWindow is how close the next, more urgent reminder must be for a
	// late-fired reminder to be suppressed instead of firing twice in a row.
	CoalesceWindow = time.Minute
)

// Fetcher retrieves the upcoming events to cache. calendar.Client implements it.
type Fetcher interface {
	FetchUpcoming(ctx context.Context, calendarID string) ([]calendar.Event, error)
}

// Config configures the daemon loop.
type Config struct {
	CalendarID      string
	ReminderMinutes []int
	PollInterval    time.Duration
	TickInterval    time.Duration
	GraceWindow     time.Duration
	Sound           string
	// AuthAlertInterval overrides the 4h re-authentication alert throttle.
	AuthAlertInterval time.Duration
}

func (c *Config) applyDefaults() {
	if c.CalendarID == "" {
		c.CalendarID = "primary"
	}
	if len(c.ReminderMinutes) == 0 {
		c.ReminderMinutes = []int{5, 0}
	}
	// Descending order: earliest warning first, most urgent (0) last.
	sort.Sort(sort.Reverse(sort.IntSlice(c.ReminderMinutes)))
	if c.PollInterval <= 0 {
		c.PollInterval = DefaultPollInterval
	}
	if c.TickInterval <= 0 {
		c.TickInterval = DefaultTickInterval
	}
	if c.GraceWindow <= 0 {
		c.GraceWindow = DefaultGraceWindow
	}
	if c.Sound == "" {
		c.Sound = "Glass"
	}
	if c.AuthAlertInterval <= 0 {
		c.AuthAlertInterval = DefaultAuthAlertInterval
	}
}

// Fired describes one notification the evaluator emitted.
type Fired struct {
	Event         calendar.Event
	OffsetMinutes int
	Notification  notify.Notification
}

// Daemon is the notification scheduler.
type Daemon struct {
	cfg      Config
	fetcher  Fetcher
	notifier notify.Notifier
	state    *State

	now      func() time.Time
	logf     func(format string, args ...any)
	notifyFn func(ctx context.Context, n notify.Notification) error

	mu            sync.Mutex
	events        []calendar.Event
	lastSync      time.Time
	lastTick      time.Time
	lastAuthAlert time.Time
}

// Options are the injectable dependencies of a Daemon.
type Options struct {
	Config   Config
	Fetcher  Fetcher
	Notifier notify.Notifier
	State    *State
	// Now is the clock seam; defaults to time.Now.
	Now func() time.Time
	// Logf receives operational logs; defaults to log.Printf.
	Logf func(format string, args ...any)
}

// New builds a Daemon.
func New(opts Options) (*Daemon, error) {
	opts.Config.applyDefaults()
	if opts.State == nil {
		return nil, fmt.Errorf("daemon: state ledger is required")
	}

	d := &Daemon{
		cfg:      opts.Config,
		fetcher:  opts.Fetcher,
		notifier: opts.Notifier,
		state:    opts.State,
		now:      opts.Now,
		logf:     opts.Logf,
	}
	if d.now == nil {
		d.now = time.Now
	}
	if d.logf == nil {
		d.logf = log.Printf
	}
	d.notifyFn = func(ctx context.Context, n notify.Notification) error {
		if d.notifier == nil {
			return fmt.Errorf("no notifier configured")
		}
		return d.notifier.Notify(ctx, n)
	}
	return d, nil
}

// Config returns the effective configuration.
func (d *Daemon) Config() Config { return d.cfg }

// State returns the deduplication ledger.
func (d *Daemon) State() *State { return d.state }

// Events returns a copy of the cached events.
func (d *Daemon) Events() []calendar.Event {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]calendar.Event(nil), d.events...)
}

// SetEvents replaces the cached events (used on startup and by tests).
func (d *Daemon) SetEvents(events []calendar.Event) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.events = append([]calendar.Event(nil), events...)
}

// LastSync returns the timestamp of the last successful sync.
func (d *Daemon) LastSync() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastSync
}

// ---------------------------------------------------------------------------
// Notification copy
// ---------------------------------------------------------------------------

// clockLayout renders times as "10:00 AM".
const clockLayout = "3:04 PM"

// BuildNotification renders the user-facing copy for one reminder.
//
// The subtitle always describes the *actual* time remaining, never the
// configured offset: a 5-minute reminder that is only discovered 30 seconds
// before the meeting must not claim "Starting in 5 minutes".
func BuildNotification(ev calendar.Event, now time.Time, sound string) notify.Notification {
	clock := ev.Start.Local().Format(clockLayout)
	remaining := ev.Start.Sub(now)

	var subtitle string
	switch {
	case remaining <= -time.Minute:
		subtitle = fmt.Sprintf("Started %dm ago (%s)", int((-remaining).Minutes()), clock)
	case remaining < time.Minute:
		subtitle = fmt.Sprintf("Starting now (%s)", clock)
	default:
		minutes := int(remaining.Round(time.Minute) / time.Minute)
		if minutes < 1 {
			minutes = 1
		}
		unit := "minutes"
		if minutes == 1 {
			unit = "minute"
		}
		subtitle = fmt.Sprintf("Starting in %d %s (%s)", minutes, unit, clock)
	}

	return notify.Notification{
		Title:    ev.Title,
		Subtitle: subtitle,
		Message:  clickMessage(ev),
		OpenURL:  ev.MeetingURL,
		Sound:    sound,
		GroupID:  fmt.Sprintf("gcal-alerts-%s", ev.ID),
	}
}

// clickMessage describes what clicking the notification does.
func clickMessage(ev calendar.Event) string {
	if ev.MeetingURL == "" || ev.MeetingURL == ev.HtmlLink {
		return "Click to open in Google Calendar"
	}
	host := notify.HostOf(ev.MeetingURL)
	if host == "" {
		return "Click to join meeting"
	}
	return fmt.Sprintf("Click to join meeting (%s)", host)
}

// ---------------------------------------------------------------------------
// Evaluation
// ---------------------------------------------------------------------------

// EvaluateEvents runs one local evaluation pass at now.
//
// For each event it finds every reminder whose trigger time has passed, keeps
// only the most urgent one, and coalesces: the chosen reminder and all earlier
// ones are marked fired so a late wake-up cannot produce a stale "5 minutes"
// banner after the "starting now" one.
func (d *Daemon) EvaluateEvents(now time.Time) []Fired {
	events := d.Events()
	fired := make([]Fired, 0, len(events))

	for _, ev := range events {
		if ev.ID == "" || ev.Start.IsZero() {
			continue
		}
		// Ended, or past the catch-up grace window.
		if now.After(ev.End) || now.After(ev.Start.Add(d.cfg.GraceWindow)) {
			continue
		}

		due := dueOffsets(ev, now, d.cfg.ReminderMinutes)
		if len(due) == 0 {
			continue
		}

		// dueOffsets is descending, so the last element is the most urgent.
		chosen := due[len(due)-1]

		// Late discovery: if the more urgent reminder is only moments away,
		// staying silent now avoids two near-identical alerts a few seconds
		// apart. The more urgent one fires on its own tick and marks this one.
		if imminent := d.imminentMoreUrgent(ev, chosen, now); imminent != nil {
			d.logf("deferring %dm reminder for %q: %dm reminder fires in %s",
				chosen, ev.Title, *imminent, ev.Start.Add(-time.Duration(*imminent)*time.Minute).Sub(now).Round(time.Second))
			continue
		}

		chosenKey := StateKey(ev.ID, ev.Start, chosen)
		if d.state.HasFiredKey(chosenKey) {
			continue
		}

		n := BuildNotification(ev, now, d.cfg.Sound)
		if err := d.notifyFn(context.Background(), n); err != nil {
			d.logf("ERROR: notify %q: %v", ev.Title, err)
			// Do not mark as fired; the next tick retries.
			continue
		}

		// Mark the chosen reminder plus every earlier (larger) one.
		keys := make([]string, 0, len(due))
		for _, off := range due {
			if off >= chosen {
				keys = append(keys, StateKey(ev.ID, ev.Start, off))
			}
		}
		if err := d.state.MarkFiredKeys(keys); err != nil {
			d.logf("WARN: persist state: %v", err)
		}

		d.logf("notified: %q (%dm reminder, %s)", ev.Title, chosen, n.Subtitle)
		fired = append(fired, Fired{Event: ev, OffsetMinutes: chosen, Notification: n})
	}

	return fired
}

// imminentMoreUrgent reports whether a more urgent reminder for ev is not yet
// due but will be within CoalesceWindow. It returns that offset, or nil.
func (d *Daemon) imminentMoreUrgent(ev calendar.Event, chosen int, now time.Time) *int {
	next := -1
	for _, off := range d.cfg.ReminderMinutes {
		if off < chosen && (next == -1 || off > next) {
			next = off
		}
	}
	if next == -1 {
		return nil
	}
	trigger := ev.Start.Add(-time.Duration(next) * time.Minute)
	wait := trigger.Sub(now)
	if wait > 0 && wait <= CoalesceWindow {
		return &next
	}
	return nil
}

// dueOffsets returns the reminder offsets whose trigger time has passed,
// preserving the descending input order.
func dueOffsets(ev calendar.Event, now time.Time, reminders []int) []int {
	due := make([]int, 0, len(reminders))
	for _, off := range reminders {
		trigger := ev.Start.Add(-time.Duration(off) * time.Minute)
		if !now.Before(trigger) {
			due = append(due, off)
		}
	}
	return due
}

// isAuthErr is a seam over auth.IsAuthError so the scheduler stays testable.
var isAuthErr = auth.IsAuthError

// ---------------------------------------------------------------------------
// Sync
// ---------------------------------------------------------------------------

// Sync fetches the latest events and replaces the cache.
//
// Authentication failures trigger a throttled user-facing notification; all
// other errors are logged and leave the cache untouched so cached events keep
// delivering reminders.
func (d *Daemon) Sync(ctx context.Context) error {
	if d.fetcher == nil {
		return fmt.Errorf("daemon: no fetcher configured")
	}

	events, err := d.fetcher.FetchUpcoming(ctx, d.cfg.CalendarID)
	now := d.now()
	if err != nil {
		d.mu.Lock()
		d.lastSync = now
		d.mu.Unlock()

		if isAuthErr(err) {
			d.alertAuthFailure(ctx, now, err)
		} else {
			d.logf("ERROR: calendar sync failed: %v", err)
		}
		return err
	}

	d.SetEvents(events)
	d.mu.Lock()
	d.lastSync = now
	d.mu.Unlock()
	d.logf("synced %d upcoming event(s)", len(events))
	return nil
}

// alertAuthFailure notifies the user that re-authentication is required,
// throttled to once per AuthAlertInterval.
func (d *Daemon) alertAuthFailure(ctx context.Context, now time.Time, cause error) {
	d.mu.Lock()
	last := d.lastAuthAlert
	if !last.IsZero() && now.Sub(last) < d.cfg.AuthAlertInterval {
		d.mu.Unlock()
		d.logf("WARN: calendar auth expired (%v); alert already sent at %s", cause, last.Format(time.RFC3339))
		return
	}
	d.lastAuthAlert = now
	d.mu.Unlock()

	d.logf("ERROR: calendar auth expired: %v", cause)

	n := notify.Notification{
		Title:    "gcal-alerts: Calendar Auth Expired",
		Subtitle: "Action Required",
		Message:  "Run 'gcal-alerts auth login' in Terminal to reconnect Google Calendar.",
		Sound:    d.cfg.Sound,
		GroupID:  "gcal-alerts-auth-expired",
	}
	if err := d.notifyFn(ctx, n); err != nil {
		d.logf("ERROR: send auth alert: %v", err)
	}
}

// ---------------------------------------------------------------------------
// Run loop
// ---------------------------------------------------------------------------

// Run executes the daemon until ctx is cancelled.
func (d *Daemon) Run(ctx context.Context) error {
	d.logf("gcal-alerts daemon starting: calendar=%q reminders=%v poll=%s tick=%s grace=%s",
		d.cfg.CalendarID, d.cfg.ReminderMinutes, d.cfg.PollInterval, d.cfg.TickInterval, d.cfg.GraceWindow)

	// Startup: sync, then evaluate immediately so a restart never loses a
	// reminder that is already due.
	if err := d.Sync(ctx); err != nil {
		d.logf("WARN: initial sync failed; continuing with cached state: %v", err)
	}
	d.Tick(ctx, d.now())

	syncTicker := time.NewTicker(d.cfg.PollInterval)
	defer syncTicker.Stop()
	evalTicker := time.NewTicker(d.cfg.TickInterval)
	defer evalTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			d.logf("gcal-alerts daemon stopping: %v", ctx.Err())
			return nil
		case <-syncTicker.C:
			if err := d.Sync(ctx); err != nil {
				d.logf("WARN: scheduled sync failed: %v", err)
			}
		case now := <-evalTicker.C:
			d.Tick(ctx, now)
		}
	}
}

// Tick performs one evaluation pass, plus a catch-up sync when the machine just
// woke from sleep or the poll interval has elapsed since the last sync.
func (d *Daemon) Tick(ctx context.Context, now time.Time) []Fired {
	d.mu.Lock()
	prevTick := d.lastTick
	d.lastTick = now
	lastSync := d.lastSync
	d.mu.Unlock()

	wokeFromSleep := !prevTick.IsZero() && now.Sub(prevTick) > 2*d.cfg.TickInterval

	// Evaluate cached events first: zero network latency after a wake-up.
	fired := d.EvaluateEvents(now)

	if wokeFromSleep {
		d.logf("detected sleep/wake (tick gap %s); running catch-up sync", now.Sub(prevTick).Round(time.Second))
	}
	if wokeFromSleep || now.Sub(lastSync) >= d.cfg.PollInterval {
		if err := d.Sync(ctx); err != nil {
			d.logf("WARN: catch-up sync failed: %v", err)
		}
		// Newly fetched events may already be due (e.g. a meeting added while
		// the laptop slept); evaluate once more without notifying twice.
		fired = append(fired, d.EvaluateEvents(now)...)
	}
	return fired
}

// Describe renders a one-line summary of the effective configuration.
func Describe(cfg Config) string {
	parts := make([]string, 0, len(cfg.ReminderMinutes))
	for _, m := range cfg.ReminderMinutes {
		parts = append(parts, fmt.Sprintf("%dm", m))
	}
	return fmt.Sprintf("calendar=%s reminders=%s sound=%s",
		cfg.CalendarID, strings.Join(parts, ","), cfg.Sound)
}
