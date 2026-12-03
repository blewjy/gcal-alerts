> **Note:** this is the original specification of record, kept for reference.
> The project shipped as **`gcal-alerts`** (`github.com/blewjy/gcal-alerts`) and
> the OAuth client is now bundled with the binary, so `auth login` needs no
> `credentials.json`; `--credentials` remains an optional override. Every other
> decision below (paths, dedupe keys, coalescing, filters) is implemented as
> written.

# `gcal-cli` — Comprehensive Implementation Plan

## 1. Overview & Objective
`gcal-cli` is a single-purpose, rock-solid macOS CLI application written in Go (`go1.26+`, `darwin/arm64`) that authenticates with Google Calendar using read-only OAuth 2.0 permissions (`https://www.googleapis.com/auth/calendar.readonly`) and triggers native macOS notifications when meetings are about to start.

### Why This Exists
The user wants to **never miss a meeting** without running a bloated full-scale calendar app. Reliability, simplicity, native macOS notifications with click-to-join video call support, sleep/wake resilience, and zero silent failures are the top priorities.

---

## 2. Settled Architectural Decisions

| Area | Decision |
|---|---|
| **Language & Runtime** | Go (`go1.26+`), single static binary |
| **OAuth Scope** | `https://www.googleapis.com/auth/calendar.readonly` (`calendar.CalendarReadonlyScope`) |
| **OAuth Flow** | Localhost ephemeral port HTTP callback (`127.0.0.1:0`), `AccessType: "offline"`, `Prompt: "consent"` |
| **Config & Token Storage** | `~/.config/gcal-cli/` (`0700` dir; `0600` on `credentials.json`, `token.json`, `state.json`) |
| **Logs Path** | `~/Library/Logs/gcal-cli.log` |
| **Notification Backend** | `terminal-notifier` (via Homebrew) with `-open <URL>` click-to-join & sound; automatic fallback to `/usr/bin/osascript` |
| **Notification Schedule** | Fixed schedule per event: default `5` minutes before start and `0` minutes (at start), configurable via `config.json` |
| **Event Filtering** | Primary calendar (`"primary"` by default); skip all-day events, skip `cancelled` events, skip `outOfOffice`/`workingLocation`/`focusTime`, skip events where user (`self == true`) has `responseStatus == "declined"` |
| **Click Action (URL Priority)** | 1. `conferenceData` video entryPoint -> 2. `hangoutLink` -> 3. Regex match (Meet/Zoom/Teams/Webex) in `location` or `description` -> 4. Event `htmlLink` |
| **Sync vs. Evaluation Loop** | Decoupled: Poll Google Calendar API every 5 minutes (caching next 24h of events in memory); evaluate notification triggers locally every 15 seconds |
| **Sleep/Wake Catch-Up** | 10-minute grace window after event start (`now <= start + 10m` and `now < end`). If multiple reminders (`5m` and `0m`) are simultaneously overdue on wake, coalesce and fire **only** the most urgent one (`0m`) |
| **Deduplication Key** | `<EventID>|<StartTimeRFC3339>|<OffsetMinutes>` persisted in `~/.config/gcal-cli/state.json` (reschedule-aware & restart-safe) |
| **Silent Auth Failure Alert** | If token refresh fails (`invalid_grant` / HTTP 401), fire a native macOS notification alerting the user to run `gcal-cli auth login` (throttled to once every 4 hours) |
| **Background Execution** | Foreground `gcal-cli run` + managed macOS `LaunchAgent` (`~/Library/LaunchAgents/com.gcal-cli.agent.plist`) via `gcal-cli service install/uninstall/status/logs` |

---

## 3. Repository & Directory Structure

```text
~/Develop/gcal-cli/
├── cmd/
│   └── gcal-cli/
│       └── main.go                  # CLI entrypoint, subcommand routing, signal handling
├── internal/
│   ├── auth/
│   │   ├── oauth.go                 # OAuth2 config, browser login flow, PersistingTokenSource, Status/Logout
│   │   └── oauth_test.go            # Tests for token persistence and callback handler
│   ├── calendar/
│   │   ├── model.go                 # Domain types: Event, AttendeeStatus
│   │   ├── client.go                # Google Calendar v3 API wrapper (ListUpcomingEvents)
│   │   ├── filter.go                # ShouldNotify() smart meeting filter
│   │   ├── links.go                 # ExtractMeetingURL() with priority rules & regexes
│   │   └── calendar_test.go         # Unit tests for filtering & link extraction
│   ├── config/
│   │   ├── config.go                # Config struct, defaults, Load/Save, file path helpers
│   │   └── config_test.go           # Unit tests for defaults, overrides, and permissions
│   ├── daemon/
│   │   ├── daemon.go                # Dual-ticker loop (5m sync + 15s eval), coalescing, auth alert throttling
│   │   ├── state.go                 # Persistent deduplication ledger (state.json) with TTL pruning
│   │   └── daemon_test.go           # Deterministic clock tests for triggers, sleep/wake coalescing, rescheduling
│   ├── notify/
│   │   ├── notify.go                # Notifier interface, TerminalNotifier, OsascriptNotifier, CompositeNotifier
│   │   └── notify_test.go           # Command builder tests & fallback behavior tests
│   └── service/
│       ├── launchd.go               # LaunchAgent plist rendering & launchctl commands
│       └── launchd_test.go          # Plist XML generation tests
├── Makefile                         # build, install, test, lint targets
├── go.mod
├── go.sum
├── IMPLEMENTATION_PLAN.md
└── README.md                        # Setup instructions (Google Cloud OAuth + macOS Notification Settings)
```

---

## 4. Detailed Module Specifications

### 4.1. `internal/config` — Configuration & Paths

#### Paths
- `ConfigDir()`: `~/.config/gcal-cli` (created with `0700`)
- `CredentialsPath()`: `~/.config/gcal-cli/credentials.json` (`0600`)
- `TokenPath()`: `~/.config/gcal-cli/token.json` (`0600`)
- `ConfigFilePath()`: `~/.config/gcal-cli/config.json` (`0644`)
- `StatePath()`: `~/.config/gcal-cli/state.json` (`0600`)
- `LogFilePath()`: `~/Library/Logs/gcal-cli.log`
- `LaunchAgentPlistPath()`: `~/Library/LaunchAgents/com.gcal-cli.agent.plist`

#### `Config` Struct & Defaults
```go
type Config struct {
    CalendarID          string `json:"calendar_id"`           // default: "primary"
    ReminderMinutes     []int  `json:"reminder_minutes"`      // default: [5, 0]
    PollIntervalSeconds int    `json:"poll_interval_seconds"` // default: 300 (5m)
    TickIntervalSeconds int    `json:"tick_interval_seconds"` // default: 15 (15s)
    GraceWindowMinutes  int    `json:"grace_window_minutes"`  // default: 10 (10m)
    Sound               string `json:"sound"`                 // default: "Glass"
}
```
- If `config.json` does not exist, `config.Load()` returns the default `Config` without error.
- Sort `ReminderMinutes` in descending order on load (e.g., `[5, 0]`) so evaluation logic can iterate from earliest warning to most urgent (`0`).

---

### 4.2. `internal/auth` — Google OAuth 2.0 (`calendar.readonly`)

#### Login Flow (`gcal-cli auth login [--credentials <path>]`)
1. **Credentials Ingestion**:
   - If `--credentials <path>` flag is provided, read the file, validate it parses via `google.ConfigFromJSON(data, calendar.CalendarReadonlyScope)`, and copy it to `~/.config/gcal-cli/credentials.json` with `0600` permissions.
   - If `--credentials` is not provided and `~/.config/gcal-cli/credentials.json` is missing, print clear instructions on how to pass `--credentials /path/to/credentials.json` and exit with a helpful error.
2. **Localhost Callback Server**:
   - Listen on `net.Listen("tcp", "127.0.0.1:0")`.
   - Extract the assigned port and set `oauthConfig.RedirectURL = fmt.Sprintf("http://127.0.0.1:%d/callback", port)`.
   - Generate a random 16-byte hex `state` string.
   - Build auth URL:
     ```go
     authURL := oauthConfig.AuthCodeURL(
         state,
         oauth2.AccessTypeOffline,
         oauth2.SetAuthURLParam("prompt", "consent"),
     )
     ```
   - Print the URL to stdout and automatically open it in macOS default browser via `exec.Command("open", authURL).Start()`.
   - When `/callback` receives the request:
     - Verify `r.URL.Query().Get("state") == state`.
     - Exchange `code` via `oauthConfig.Exchange(ctx, code)`.
     - Write a friendly HTML response (`"Authentication successful! You may close this tab and return to the terminal."`).
     - Save token atomically (write to temp file in `~/.config/gcal-cli/`, `chmod 0600`, rename to `token.json`).
     - Shut down the local HTTP server gracefully.

#### Automatic Token Refresh Persistence (`PersistingTokenSource`)
- Standard `oauth2.ReuseTokenSource` refreshes tokens in memory when `AccessToken` expires, but does not write the new token to disk.
- Implement a mutex-protected `persistingTokenSource` wrapping the underlying `oauth2.TokenSource`:
  - Whenever `Token()` returns a token whose `AccessToken` or `Expiry` differs from the last saved token, atomically persist the updated token to `~/.config/gcal-cli/token.json` (`0600`).

#### Auth Error Detection
- Expose `IsAuthError(err error) bool` that checks if an error is an `*oauth2.RetrieveError` (e.g., `invalid_grant`, HTTP 400/401) or `*googleapi.Error` with `Code == 401`.

#### Other Auth Subcommands
- `gcal-cli auth status`: Loads token & client, calls `srv.CalendarList.Get("primary").Do()`, and prints the authenticated account's primary calendar ID (`Summary` / `Id`), token expiry, and whether a refresh token is present.
- `gcal-cli auth logout`: Removes `~/.config/gcal-cli/token.json`.

---

### 4.3. `internal/calendar` — Fetching, Filtering & Meeting Link Extraction

#### Normalized `Event` Domain Struct
```go
type Event struct {
    ID          string
    Title       string
    Start       time.Time
    End         time.Time
    MeetingURL  string // Extracted video call link (or fallback HtmlLink)
    HtmlLink    string
    Location    string
    Status      string
    AllDay      bool
    EventType   string
    SelfStatus  string // "accepted", "tentative", "needsAction", "declined", or ""
}
```

#### Fetching (`ListUpcomingEvents`)
- Query parameters on `srv.Events.List(calendarID)`:
  - `SingleEvents(true)` (critical: expands recurring events into individual occurrences)
  - `OrderBy("startTime")`
  - `TimeMin(now.Add(-15 * time.Minute).Format(time.RFC3339))`
  - `TimeMax(now.Add(24 * time.Hour).Format(time.RFC3339))`
  - `MaxResults(250)`
  - `Context(ctx)` (with a 30-second timeout per API request)

#### Smart Meeting Filter (`ShouldNotify(ev *calendar.Event) bool`)
Return `false` if ANY of the following hold:
1. `ev == nil`
2. `ev.Status == "cancelled"`
3. `ev.Start == nil || ev.Start.DateTime == ""` (all-day events use `ev.Start.Date` and have empty `DateTime`)
4. `ev.EventType == "outOfOffice" || ev.EventType == "workingLocation" || ev.EventType == "focusTime"`
5. In `ev.Attendees`, there is an attendee with ` attendee.Self == true && attendee.ResponseStatus == "declined"`.

Otherwise return `true`. If `ev.Summary == ""`, default `Title` to `"(No title)"`.

#### Video Call Link Extraction (`ExtractMeetingURL(ev *calendar.Event) string`)
Check in exact priority order:
1. **`ev.ConferenceData`**:
   - Iterate `ev.ConferenceData.EntryPoints`: if `ep.EntryPointType == "video"` and `ep.Uri != ""`, return `ep.Uri`.
2. **`ev.HangoutLink`**:
   - If `ev.HangoutLink != ""`, return `ev.HangoutLink`.
3. **Regex scan on `ev.Location` then `ev.Description`**:
   Match the first URL matching any of these patterns:
   - Google Meet: `https://meet\.google\.com/[a-z]{3}-[a-z]{4}-[a-z]{3}(?:\?[^\s"<>]*)?`
   - Zoom: `https://(?:[a-zA-Z0-9-]+\.)?zoom\.us/[jw]/[^\s"<>]+`
   - Microsoft Teams: `https://teams\.(?:microsoft|live)\.com/l/meetup-join/[^\s"<>]+`
   - Webex: `https://(?:[a-zA-Z0-9-]+\.)?webex\.com/(?:meet|join)/[^\s"<>]+`
4. **Fallback**:
   - Return `ev.HtmlLink`.

---

### 4.4. `internal/notify` — Native macOS Notification Engine

#### Interface
```go
type Notification struct {
    Title    string
    Subtitle string
    Message  string
    OpenURL  string
    Sound    string
    GroupID  string
}

type Notifier interface {
    Notify(ctx context.Context, n Notification) error
}
```

#### Primary Driver: `terminal-notifier`
- Binary resolution: Check `exec.LookPath("terminal-notifier")`, then explicitly check `/opt/homebrew/bin/terminal-notifier` and `/usr/local/bin/terminal-notifier` (important when running inside `launchd` where `$PATH` may be minimal).
- Arguments:
  ```go
  args := []string{
      "-title", n.Title,
      "-subtitle", n.Subtitle,
      "-message", n.Message,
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
  ```
- Note on `terminal-notifier` escaping: If `n.Title` or `n.Message` starts with `[` or `-`, `terminal-notifier` can misinterpret it unless prefixed with a zero-width space or space; prepend `" "` if a string starts with `[` or `-`.

#### Fallback Driver: `osascript`
- If `terminal-notifier` is not found or returns an error, log a warning and run `/usr/bin/osascript`:
  ```go
  script := fmt.Sprintf(
      `display notification %q with title %q subtitle %q sound name %q`,
      n.Message, n.Title, n.Subtitle, n.Sound,
  )
  exec.CommandContext(ctx, "/usr/bin/osascript", "-e", script)
  ```

#### Notification Copy Formatting
- **5-minute warning (`offset > 0`)**:
  - `Title`: `<Event.Title>`
  - `Subtitle`: `Starting in 5 minutes (10:00 AM)`
  - `Message`: `Click to join meeting (meet.google.com)` (or `Click to open in Google Calendar` if fallback)
- **At-start notification (`offset == 0`)**:
  - `Title`: `<Event.Title>`
  - `Subtitle`: `Starting now (10:00 AM)` (or if `now - start >= 1m` due to wake from sleep: `Started 2m ago (10:00 AM)`)
  - `Message`: `Click to join meeting (meet.google.com)`
- **`GroupID`**: `fmt.Sprintf("gcal-cli-%s", event.ID)` — using the same group ID per event allows the `"Starting now"` notification to cleanly replace a lingering `"Starting in 5 minutes"` banner.

---

### 4.5. `internal/daemon` — Scheduler, Sleep/Wake Coalescing & State Persistence

#### Persistent State (`internal/daemon/state.go`)
- Stores a map of `key -> firedAtTimestamp (RFC3339)` in `~/.config/gcal-cli/state.json`.
- Key format:
  ```go
  func StateKey(eventID string, startTime time.Time, offsetMinutes int) string {
      return fmt.Sprintf("%s|%s|%d", eventID, startTime.UTC().Format(time.RFC3339), offsetMinutes)
  }
  ```
- Why include `startTime` in the key?
  - Recurring event instances or rescheduled meetings get a new `startTime`. If a meeting moves from 2:00 PM to 3:00 PM, the 3:00 PM instance has a fresh key and will still fire!
- Pruning: On every `Save()`, prune entries whose `firedAtTimestamp` is older than 48 hours so `state.json` stays tiny forever.

#### Evaluation & Coalescing Algorithm (`EvaluateEvents`)
Given `now time.Time`, cached `events []calendar.Event`, `reminderMinutes []int` (sorted descending, e.g. `[5, 0]`), and `graceWindow time.Duration` (`10m`):

For each `event` in `events`:
1. If `now.After(event.End)` or `now.After(event.Start.Add(graceWindow))`:
   - Event is past the grace window or already ended; skip.
2. Find all `offset` values in `reminderMinutes` where:
   - `triggerTime := event.Start.Add(-time.Duration(offset) * time.Minute)`
   - `now >= triggerTime` (i.e. `!now.Before(triggerTime)`)
3. If no offsets have reached their `triggerTime`, continue to next event.
4. **Coalesce**: Pick the **smallest** due offset (i.e. the most urgent one, such as `0` over `5`).
   - Check if `state.HasFired(event.ID, event.Start, chosenOffset)`:
     - If already fired, do nothing.
     - If NOT fired:
       - Fire notification for `chosenOffset`.
       - Mark `chosenOffset` AND all larger (earlier) offsets in `reminderMinutes` as fired in `state` and persist `state.json`.
       - *(Example: Laptop was asleep at 9:54 AM for a 10:00 AM meeting, and wakes up at 10:01 AM. Both `5m` and `0m` triggers are due. Coalescing fires only the `0m` "Starting now" notification and marks both `5m` and `0m` as sent so `5m` never fires afterward.)*

#### Daemon Loop (`Run(ctx context.Context)`)
1. On startup:
   - Load `state.json`.
   - Perform initial Calendar sync immediately.
   - Run `EvaluateEvents` immediately.
2. Start two tickers:
   - `syncTicker := time.NewTicker(pollInterval)` (5 minutes)
   - `evalTicker := time.NewTicker(tickInterval)` (15 seconds)
3. **Sleep/Wake Fast Sync Detection**:
   - In `evalTicker`, record `lastTickTime`. If `now.Sub(lastTickTime) > 2*tickInterval` (indicating the Mac just woke from sleep) or `now.Sub(lastSyncTime) >= pollInterval`:
     - Immediately run `EvaluateEvents` on cached events first (zero network latency!), then trigger an immediate background Calendar sync.
4. **Auth Failure Alerting**:
   - If `sync` returns an error where `auth.IsAuthError(err) == true`:
     - Check `lastAuthAlertTime`. If `lastAuthAlertTime.IsZero() || now.Sub(lastAuthAlertTime) >= 4*time.Hour`:
       - Send native macOS notification:
         - `Title`: `"gcal-cli: Calendar Auth Expired"`
         - `Subtitle`: `"Action Required"`
         - `Message`: `"Run 'gcal-cli auth login' in Terminal to reconnect Google Calendar."`
       - Update `lastAuthAlertTime = now`.

---

### 4.6. `internal/service` — macOS `LaunchAgent` Management

#### Plist Template (`~/Library/LaunchAgents/com.gcal-cli.agent.plist`)
```xml
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>com.gcal-cli.agent</string>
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
```

#### Service Commands
- `gcal-cli service install`:
  - Resolves `os.Executable()` (and `filepath.EvalSymlinks`) for `BinaryPath`.
  - Ensures `~/Library/LaunchAgents` and `~/Library/Logs` exist.
  - Writes the plist file.
  - Runs `launchctl bootout gui/<uid> <plistPath>` (ignores error if not loaded).
  - Runs `launchctl bootstrap gui/<uid> <plistPath>`.
  - Prints confirmation and log file location.
- `gcal-cli service uninstall`:
  - Runs `launchctl bootout gui/<uid> <plistPath>`.
  - Removes `<plistPath>`.
- `gcal-cli service status`:
  - Checks if `<plistPath>` exists and runs `launchctl print gui/<uid>/com.gcal-cli.agent` to report whether the service is loaded/running and its PID.
- `gcal-cli service logs [-f]`:
  - Prints the last 50 lines of `~/Library/Logs/gcal-cli.log` (or follows with `tail -n 50 -f` if `-f` is passed).

---

### 4.7. CLI Commands & UX (`cmd/gcal-cli/main.go`)

1. `gcal-cli auth login [--credentials <file>]`
2. `gcal-cli auth status`
3. `gcal-cli auth logout`
4. `gcal-cli upcoming`
   - Fetches next 24h of events, applies `ShouldNotify`, and prints a clean formatted table:
     - Start Time (local timezone)
     - Time Until Start (e.g. `in 42m`)
     - Event Title
     - Extracted Join Link (`https://meet.google.com/...` or Calendar link)
5. `gcal-cli test-notify`
   - Sends an immediate notification via `notify.Notifier`:
     - Title: `"gcal-cli Test Meeting"`
     - Subtitle: `"Starting now"`
     - Message: `"Click this notification to verify URL opening works"`
     - OpenURL: `"https://calendar.google.com"`
     - Sound: configured sound (`"Glass"`)
6. `gcal-cli run`
   - Runs the daemon in the foreground until `SIGINT` / `SIGTERM`.
7. `gcal-cli service install | uninstall | status | logs [-f]`
8. `gcal-cli version` / `gcal-cli help`

---

## 5. Testing & Verification Checklist

1. **Unit Tests (`go test ./...`)**:
   - `internal/calendar`:
     - All-day events skipped.
     - Cancelled events skipped.
     - Declined events (`Self: true, ResponseStatus: "declined"`) skipped; accepted/tentative/needsAction included.
     - `outOfOffice`, `workingLocation`, `focusTime` events skipped.
     - Link extraction priority: `conferenceData` > `hangoutLink` > regex in `location` > regex in `description` > `htmlLink`.
     - Regex patterns tested against Google Meet, Zoom, Teams, and Webex links.
   - `internal/daemon`:
     - Normal progression: `T-6m` (nothing) -> `T-5m` (fires 5m) -> `T-4m` (nothing, deduplicated) -> `T-0m` (fires 0m) -> `T+1m` (nothing, deduplicated).
     - Sleep/Wake Coalescing: Jump from `T-10m` directly to `T+2m` -> fires **only** `0m` notification, marks `5m` and `0m` as fired.
     - Past Grace Window: Jump from `T-10m` directly to `T+15m` -> fires nothing.
     - Rescheduled Event: Event `evt-1` fires at 10:00 AM, then is moved to 11:00 AM -> fires again for the 11:00 AM start time.
   - `internal/notify`:
     - Verifies command arguments constructed for `terminal-notifier` and `osascript` fallback.
   - `internal/service`:
     - Verifies rendered plist XML structure.
2. **Integration Smoke Checks**:
   - Install `terminal-notifier` via `brew install terminal-notifier`.
   - Build binary (`make build`) and run `./bin/gcal-cli test-notify` to confirm native macOS notification appears with sound and opens browser on click.
   - Verify all CLI help/subcommands exit cleanly.
