# gcal-alerts

Native macOS notifications for Google Calendar meetings — a few minutes before
they start, and again at the start time. Click the notification to jump straight
into the Meet / Zoom / Teams / Webex call.

```bash
curl -fsSL https://raw.githubusercontent.com/blewjy/gcal-alerts/main/install.sh | bash
gcal-alerts auth login      # opens Google's consent screen in your browser
gcal-alerts test-notify     # verify notifications work
gcal-alerts service install # start the background agent
```

That's it — no Google Cloud project, no `credentials.json`, no config file, and
no Homebrew. The installer verifies the download against the release checksums,
puts the binary in `~/.local/bin`, and sets up `terminal-notifier` if it is
missing.

- Read-only (`calendar.readonly`) — it can never modify your calendar.
- Runs as a lightweight background `LaunchAgent`; no menu bar app, no Electron.
- Survives sleep/wake: if your Mac wakes up mid-meeting you get **one** urgent
  "started 2m ago" alert, never a stale "5 minutes" banner afterwards.
- Reminders are de-duplicated on disk, so restarts and re-syncs never double-fire.
  Rescheduled and recurring meetings still notify (the start time is part of the
  dedupe key).
- Silent failures are surfaced: if OAuth breaks you get a macOS alert telling you
  exactly which command to run (throttled to once every 4 hours).

```
$ gcal-alerts upcoming
START                IN            EVENT               JOIN
-------------------  ------------  ------------------  ----------------------------------
Fri Jan 2 10:00 AM   in 42m        Design review       https://meet.google.com/abc-defg-hij
Fri Jan 2 11:30 AM   in 2h 12m     1:1 with Sam        https://zoom.us/j/1234567890
```

---

## Install

```bash
curl -fsSL https://raw.githubusercontent.com/blewjy/gcal-alerts/main/install.sh | bash
```

The script is a plain shell file — [read it first](install.sh) if you prefer. It:

1. resolves the latest release (pin one with `--version v0.1.0`),
2. downloads the universal macOS binary and **verifies its SHA-256** against the
   release's `checksums.txt`,
3. installs it to `~/.local/bin/gcal-alerts` (override with `--prefix /usr/local`),
4. installs `terminal-notifier` if it is missing — via Homebrew when available,
   otherwise straight from its GitHub release into `~/.local/opt`,
5. prints the exact next commands.

```bash
install.sh --version v0.1.0        # pin a release
install.sh --prefix /usr/local     # install elsewhere (may need sudo)
install.sh --no-terminal-notifier  # notifications only via osascript
install.sh --uninstall             # remove the binary + LaunchAgent (keeps config)
```

To upgrade, re-run the installer (or `gcal-alerts ...` stays as-is and you run
`curl ... | bash` again). **After upgrading, re-run
`gcal-alerts service uninstall && gcal-alerts service install`** — the plist pins
the absolute binary path.

Other options:

```bash
go install github.com/blewjy/gcal-alerts/cmd/gcal-alerts@latest   # needs Go 1.26+
git clone https://github.com/blewjy/gcal-alerts && cd gcal-alerts && make build && make install
```

---

## Quick start

```bash
gcal-alerts auth login
```

A browser window opens Google's consent screen. Approve **only** read access to
your calendar; the browser then shows *"Authentication successful!"* and the token
is stored at `~/.config/gcal-alerts/token.json` (mode `0600`).

```bash
gcal-alerts auth status     # confirm the account + that a refresh token exists
gcal-alerts test-notify     # you should get a notification with a sound
gcal-alerts upcoming        # what's coming up in the next 24h
gcal-alerts service install # run it in the background from now on
```

### About the notification backend

| Backend | Click to join | Grouping (replace old banner) | Where it comes from |
|---|---|---|---|
| `terminal-notifier` | yes | yes | the installer (Homebrew or the project's own release zip) |
| `/usr/bin/osascript` | no | no | built into macOS, used automatically as a fallback |

`gcal-alerts` falls back to `osascript` whenever `terminal-notifier` is missing or
fails, so you always get *a* notification — you just lose click-to-open. Check
which one is in use with `gcal-alerts test-notify`.

### Set the notification style to **Persistent**

By default macOS shows notifications as temporary banners that vanish after a few
seconds — easy to miss. To keep meeting alerts on screen until you act on them:

1. **System Settings → Notifications → terminal-notifier**
2. **Allow notifications**
3. Under **Alert style**, choose **Persistent**

The names differ by macOS version: `Persistent` (macOS 26+) is the old `Alerts`,
and `Temporary` is the old `Banners`. Pick the one that stays until dismissed.

If `terminal-notifier` is not listed, run `gcal-alerts test-notify` once — the app
only appears after it has posted a notification.

---

## The OAuth client

`gcal-alerts` ships with its own Google OAuth "Desktop app" client, so there is
nothing to set up: `gcal-alerts auth login` talks to Google directly.

Worth knowing:

- **What is stored:** only an OAuth token, in `~/.config/gcal-alerts/token.json`
  (`0600`). Calendar data is never uploaded anywhere; there is no telemetry. The
  token is refreshed automatically and written back atomically.
- **Desktop-app client secrets are not confidential.** Google treats them as
  public for installed apps (the same model the `gcloud` CLI uses), so the secret
  in this repo is not a vulnerability — but it does mean quota is shared.
- **The app is not Google-verified.** On first login you may see *"Google hasn't
  verified this app"*; click **Advanced → Go to gcal-alerts (unsafe)**. Until the
  project passes Google's verification review for the sensitive
  `calendar.readonly` scope, the number of users is capped (~100) and the warning
  stays. Verification needs a homepage, privacy policy and demo video; it is a
  project-owner task, not something a user can bypass.

### Use your own Google Cloud project instead

If you would rather not share the bundled client (or you need to exceed the cap),
create your own Desktop-app client and pass it in:

```bash
gcal-alerts auth login --credentials ~/Downloads/credentials.json
```

1. [Google Cloud Console](https://console.cloud.google.com/) → create/select a
   project.
2. **APIs & Services → Library → Google Calendar API → Enable.**
3. **OAuth consent screen** → User type *External*, add the
   `https://www.googleapis.com/auth/calendar.readonly` scope, then
   **Publish app → In Production**.
4. **Credentials → Create credentials → OAuth client ID → Desktop app** → download
   the JSON.

> **Publish the consent screen to "In Production".** While it is in *Testing*,
> Google issues refresh tokens that **expire after 7 days**, so `gcal-alerts`
> would lose access every week.

The supplied file is validated and copied to `~/.config/gcal-alerts/credentials.json`
(`0600`); it then takes precedence over the bundled client and survives restarts.
`gcal-alerts auth logout` deletes the token; `gcal-alerts auth status` shows whether
the `bundled` or `custom` client is in use.

---

## Background agent

```bash
gcal-alerts service install
gcal-alerts service status
gcal-alerts service logs          # last 50 lines
gcal-alerts service logs -f       # follow
gcal-alerts service uninstall
```

`service install` writes `~/Library/LaunchAgents/com.gcal-alerts.agent.plist`,
points it at the current binary with `run`, and loads it via
`launchctl bootstrap gui/$UID`. It starts at login and launchd keeps it alive.
Logs go to `~/Library/Logs/gcal-alerts.log`.

Run it in the foreground for debugging with `gcal-alerts run` (Ctrl-C to stop).

> The plist stores the absolute path of the binary, so re-run
> `gcal-alerts service uninstall && gcal-alerts service install` after moving or
> upgrading it (e.g. after re-running the installer).

---

## Configuration (optional)

Create `~/.config/gcal-alerts/config.json`:

```json
{
  "calendar_id": "primary",
  "reminder_minutes": [5, 0],
  "poll_interval_seconds": 60,
  "tick_interval_seconds": 15,
  "grace_window_minutes": 10,
  "sound": "Glass"
}
```

| Key | Default | Meaning |
|---|---|---|
| `calendar_id` | `"primary"` | Calendar to watch (an email address also works) |
| `reminder_minutes` | `[5, 0]` | Minutes before start to notify; sorted descending. Use `[5]` or `[0]` for a single alert |
| `poll_interval_seconds` | `300` | How often to re-sync with Google. `60` picks up new meetings within a minute |
| `tick_interval_seconds` | `15` | How often reminders are evaluated locally |
| `grace_window_minutes` | `10` | After a wake-up, how late a missed reminder may still fire |
| `sound` | `"Glass"` | Any name from `/System/Library/Sounds` |

Restart the agent after editing (`gcal-alerts service uninstall && gcal-alerts service install`).

---

## How it decides what to notify

**Skipped entirely:** all-day events, cancelled events, `outOfOffice`,
`workingLocation`, `focusTime` blocks, and events you declined.

**Dedupe key:** `<EventID>|<StartTimeRFC3339>|<OffsetMinutes>` in
`~/.config/gcal-alerts/state.json`. Because the start time is in the key, moving a
meeting from 2 PM to 3 PM notifies again. Entries older than 48 hours are pruned
on every save.

**Late discovery:** notifications always describe the real time remaining. If a
meeting is only picked up 30 seconds before it starts, the 5-minute reminder is
suppressed (the next more urgent reminder is under 60 s away) and you get a single
"Starting now" alert instead of two near-identical ones.

**Sleep/wake:** when several reminders are overdue at once, only the most urgent
fires — you get `Started 2m ago`, not `Starting in 5 minutes`. Past the grace
window (`start + 10m`) or once the event has ended, nothing fires.

**Join link priority:** `conferenceData` video entry point → `hangoutLink` →
Google Meet / Zoom / Teams / Webex URL found in the location or description → the
event's Google Calendar link.

**Auth failures:** `invalid_grant` / HTTP 401 triggers a native alert —
*"gcal-alerts: Calendar Auth Expired — Run 'gcal-alerts auth login'"* — at most
once every 4 hours.

---

## Files

| Path | Purpose |
|---|---|
| `~/.config/gcal-alerts/token.json` | Access + refresh token, auto-refreshed (`0600`) |
| `~/.config/gcal-alerts/credentials.json` | Only when you bring your own OAuth client (`0600`) |
| `~/.config/gcal-alerts/config.json` | Optional settings (`0644`) |
| `~/.config/gcal-alerts/state.json` | Deduplication ledger (`0600`) |
| `~/Library/Logs/gcal-alerts.log` | Background agent logs |
| `~/Library/LaunchAgents/com.gcal-alerts.agent.plist` | The LaunchAgent |

---

## Development

```bash
make test          # go test -race ./...
make test-verbose  # go test -v -race ./...
make lint          # go vet + gofmt check (+ golangci-lint if installed)
make build
make help
```

```
cmd/gcal-alerts     CLI wiring and subcommands
internal/auth       OAuth 2.0 login, bundled client, atomic token persistence
internal/calendar   API client, meeting filter, join-link extraction
internal/config     Paths, defaults, JSON config
internal/daemon     Sync + evaluation loops, sleep/wake coalescing, state ledger
internal/notify     terminal-notifier driver with osascript fallback
internal/service    LaunchAgent plist rendering + launchctl management
```

Releases are cut by tagging:

```bash
git tag -a v0.2.0 -m "gcal-alerts v0.2.0" && git push origin v0.2.0
```

The `release` workflow runs the tests, builds a universal (arm64 + amd64) binary
with GoReleaser, and attaches it plus `checksums.txt` to the GitHub release —
which is exactly what `install.sh` consumes. If the macOS runner queue is long,
the same release can be published locally:
`GITHUB_TOKEN=$(gh auth token) goreleaser release --clean`.

---

## Troubleshooting

**Nothing appears when a meeting starts**
```bash
gcal-alerts service status
gcal-alerts service logs
gcal-alerts test-notify
```
Check System Settings → Notifications → `terminal-notifier` (or `osascript` /
`Script Editor` when the fallback is in use) is allowed and set to **Persistent**.

**Notification appears but disappears** — alert style is `Temporary`/`Banners`; set
it to `Persistent`/`Alerts`.

**Click does nothing** — same cause: only persistent alerts accept clicks after
they leave the screen.

**"Access blocked: gcal-alerts has not completed the Google verification process"**
Add your account as a test user on the OAuth consent screen, or bring your own
client (see above).

**Reminders stopped after ~7 days** — the OAuth consent screen is in *Testing*;
publish it to *In Production* (or use the bundled client).

**"Access blocked … Error 400: admin_policy_enforced" on a work / Google Workspace account**
Your organisation blocks *unconfigured third-party OAuth apps* that request
sensitive scopes, and `calendar.readonly` is sensitive. This is an admin policy
about the app, not about this tool or your calendar: verified apps (Zoom,
Calendly, …) work because an admin allowed them. Two ways past it:

1. **Use an internal OAuth client from your own organisation** (self-service, no
   ticket). In a Google Cloud project that belongs to your org: enable the Google
   Calendar API, then create an OAuth consent screen with **User type:
   *Internal*** — internal apps skip verification and are trusted inside the org —
   and an OAuth client ID of type **Desktop app**. Then:

   ```bash
   gcal-alerts auth login --credentials ~/Downloads/client_secret_*.json
   ```

   `gcal-alerts auth status` will report `OAuth client: custom`.

2. **Ask IT to trust the bundled client.** Send them:

   > Please allowlist OAuth client ID
   > `40943372970-ruedc55g8j4h5e2djgiq2ck5scn85fsl.apps.googleusercontent.com`
   > (app: gcal-alerts; scope: `https://www.googleapis.com/auth/calendar.readonly`,
   > read-only calendar access) in Admin console → Security → Access and data
   > control → API controls → App access control → Configure new app →
   > **Trusted**.

   No rebuild is needed — trust is granted to the client ID.

Personal `@gmail.com` accounts have no such restriction.

**The secret iCal address is missing from Calendar settings, and an internal
client is not possible either** — some orgs disable both external sharing and
project creation. There is one path that needs no admin action: if your manager
or org allows sharing a calendar *with a specific person*, share the work
calendar with your personal `@gmail.com` account (Calendar → Settings →
*Share with specific people* → *See all event details*), then run `gcal-alerts`
on that personal account and point it at the work calendar:

```json
{ "calendar_id": "you@company.com" }
```

`calendar_id` accepts any calendar ID the authenticated account can read, not
just `primary`; verify with `gcal-alerts upcoming`. This also works on a company
laptop signed into the personal Google account, since the `admin_policy_enforced`
policy applies to the work account, not the machine.

If sharing outside the org is also blocked, only sanctioned apps (the Google
Calendar app) can read that calendar.

**Duplicate notifications** — only one process may run. Stop any foreground
`gcal-alerts run` before installing the service.

---

## License

MIT — see [LICENSE](LICENSE).
