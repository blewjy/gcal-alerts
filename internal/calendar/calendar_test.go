package calendar

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	gcal "google.golang.org/api/calendar/v3"
	"google.golang.org/api/option"
)

func at(t *testing.T, value string) time.Time {
	t.Helper()
	ts, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatalf("parse %q: %v", value, err)
	}
	return ts
}

// ---------- ShouldNotify ----------

func TestShouldNotify(t *testing.T) {
	tests := []struct {
		name string
		ev   *gcal.Event
		want bool
	}{
		{
			name: "nil event",
			ev:   nil,
			want: false,
		},
		{
			name: "ordinary timed meeting",
			ev: &gcal.Event{
				Summary: "Standup",
				Start:   &gcal.EventDateTime{DateTime: "2026-01-02T10:00:00Z"},
				Status:  "confirmed",
			},
			want: true,
		},
		{
			name: "cancelled event",
			ev: &gcal.Event{
				Summary: "Cancelled",
				Start:   &gcal.EventDateTime{DateTime: "2026-01-02T10:00:00Z"},
				Status:  "cancelled",
			},
			want: false,
		},
		{
			name: "all-day event (date only)",
			ev: &gcal.Event{
				Summary: "Holiday",
				Start:   &gcal.EventDateTime{Date: "2026-01-02"},
			},
			want: false,
		},
		{
			name: "nil start",
			ev:   &gcal.Event{Summary: "Broken"},
			want: false,
		},
		{
			name: "empty start datetime",
			ev:   &gcal.Event{Summary: "Broken", Start: &gcal.EventDateTime{}},
			want: false,
		},
		{
			name: "out of office",
			ev: &gcal.Event{
				Summary:   "OOO",
				Start:     &gcal.EventDateTime{DateTime: "2026-01-02T10:00:00Z"},
				EventType: "outOfOffice",
			},
			want: false,
		},
		{
			name: "working location",
			ev: &gcal.Event{
				Summary:   "Home",
				Start:     &gcal.EventDateTime{DateTime: "2026-01-02T10:00:00Z"},
				EventType: "workingLocation",
			},
			want: false,
		},
		{
			name: "focus time",
			ev: &gcal.Event{
				Summary:   "Focus",
				Start:     &gcal.EventDateTime{DateTime: "2026-01-02T10:00:00Z"},
				EventType: "focusTime",
			},
			want: false,
		},
		{
			name: "user declined",
			ev: &gcal.Event{
				Summary: "Declined",
				Start:   &gcal.EventDateTime{DateTime: "2026-01-02T10:00:00Z"},
				Attendees: []*gcal.EventAttendee{
					{Email: "other@example.com", ResponseStatus: "accepted"},
					{Email: "me@example.com", Self: true, ResponseStatus: "declined"},
				},
			},
			want: false,
		},
		{
			name: "user accepted",
			ev: &gcal.Event{
				Summary: "Accepted",
				Start:   &gcal.EventDateTime{DateTime: "2026-01-02T10:00:00Z"},
				Attendees: []*gcal.EventAttendee{
					{Email: "me@example.com", Self: true, ResponseStatus: "accepted"},
				},
			},
			want: true,
		},
		{
			name: "user tentative",
			ev: &gcal.Event{
				Summary: "Tentative",
				Start:   &gcal.EventDateTime{DateTime: "2026-01-02T10:00:00Z"},
				Attendees: []*gcal.EventAttendee{
					{Email: "me@example.com", Self: true, ResponseStatus: "tentative"},
				},
			},
			want: true,
		},
		{
			name: "user needsAction",
			ev: &gcal.Event{
				Summary: "Needs action",
				Start:   &gcal.EventDateTime{DateTime: "2026-01-02T10:00:00Z"},
				Attendees: []*gcal.EventAttendee{
					{Email: "me@example.com", Self: true, ResponseStatus: "needsAction"},
				},
			},
			want: true,
		},
		{
			name: "someone else declined, user accepted",
			ev: &gcal.Event{
				Summary: "Mixed",
				Start:   &gcal.EventDateTime{DateTime: "2026-01-02T10:00:00Z"},
				Attendees: []*gcal.EventAttendee{
					{Email: "other@example.com", ResponseStatus: "declined"},
					{Email: "me@example.com", Self: true, ResponseStatus: "accepted"},
				},
			},
			want: true,
		},
		{
			name: "nil attendee entries are tolerated",
			ev: &gcal.Event{
				Summary:   "Nil attendee",
				Start:     &gcal.EventDateTime{DateTime: "2026-01-02T10:00:00Z"},
				Attendees: []*gcal.EventAttendee{nil, {Email: "me@example.com", Self: true, ResponseStatus: "accepted"}},
			},
			want: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ShouldNotify(tc.ev); got != tc.want {
				t.Fatalf("ShouldNotify() = %v, want %v", got, tc.want)
			}
		})
	}
}

// ---------- ExtractMeetingURL ----------

func TestExtractMeetingURL(t *testing.T) {
	const (
		meet     = "https://meet.google.com/abc-defg-hij"
		zoom     = "https://us02web.zoom.us/j/1234567890?pwd=abcdef"
		teams    = "https://teams.microsoft.com/l/meetup-join/19%3ameeting_xyz/0?context=%7b%7d"
		webex    = "https://acme.webex.com/meet/jane.doe"
		htmlLink = "https://www.google.com/calendar/event?eid=xyz"
	)

	tests := []struct {
		name string
		ev   *gcal.Event
		want string
	}{
		{
			name: "conferenceData video entry point wins",
			ev: &gcal.Event{
				ConferenceData: &gcal.ConferenceData{EntryPoints: []*gcal.EntryPoint{
					{EntryPointType: "phone", Uri: "tel:+15551234567"},
					{EntryPointType: "video", Uri: meet},
				}},
				HangoutLink: zoom,
				Location:    teams,
				HtmlLink:    htmlLink,
			},
			want: meet,
		},
		{
			name: "conferenceData without video falls through to hangoutLink",
			ev: &gcal.Event{
				ConferenceData: &gcal.ConferenceData{EntryPoints: []*gcal.EntryPoint{
					{EntryPointType: "phone", Uri: "tel:+15551234567"},
				}},
				HangoutLink: zoom,
				HtmlLink:    htmlLink,
			},
			want: zoom,
		},
		{
			name: "conferenceData with nil entry point is skipped",
			ev: &gcal.Event{
				ConferenceData: &gcal.ConferenceData{EntryPoints: []*gcal.EntryPoint{
					nil,
					{EntryPointType: "video", Uri: meet},
				}},
			},
			want: meet,
		},
		{
			name: "empty video uri is ignored",
			ev: &gcal.Event{
				ConferenceData: &gcal.ConferenceData{EntryPoints: []*gcal.EntryPoint{
					{EntryPointType: "video", Uri: ""},
				}},
				HangoutLink: meet,
			},
			want: meet,
		},
		{
			name: "hangoutLink beats regex",
			ev: &gcal.Event{
				HangoutLink: meet,
				Location:    zoom,
				HtmlLink:    htmlLink,
			},
			want: meet,
		},
		{
			name: "location regex beats description regex",
			ev: &gcal.Event{
				Location:    "Zoom room: " + zoom,
				Description: "or meet " + meet,
				HtmlLink:    htmlLink,
			},
			want: zoom,
		},
		{
			name: "description regex when location has no link",
			ev: &gcal.Event{
				Location:    "Building 4, Room 12",
				Description: "Join here: " + teams + "\nAgenda: nothing",
				HtmlLink:    htmlLink,
			},
			want: teams,
		},
		{
			name: "google meet in description",
			ev: &gcal.Event{
				Description: "Join: " + meet + "?authuser=0",
				HtmlLink:    htmlLink,
			},
			want: meet + "?authuser=0",
		},
		{
			name: "webex in location",
			ev:   &gcal.Event{Location: webex, HtmlLink: htmlLink},
			want: webex,
		},
		{
			name: "htmlLink fallback",
			ev:   &gcal.Event{Location: "Building 4", HtmlLink: htmlLink},
			want: htmlLink,
		},
		{
			name: "nothing at all",
			ev:   &gcal.Event{},
			want: "",
		},
		{
			name: "nil event",
			ev:   nil,
			want: "",
		},
		{
			name: "Meet beats Zoom in the same field",
			ev: &gcal.Event{
				Description: "Backup " + meet + " alt " + zoom,
			},
			want: meet,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ExtractMeetingURL(tc.ev); got != tc.want {
				t.Fatalf("ExtractMeetingURL() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMeetingURLRegexes(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"meet plain", "https://meet.google.com/abc-defg-hij", "https://meet.google.com/abc-defg-hij"},
		{"meet with query", "https://meet.google.com/abc-defg-hij?authuser=1&hs=122", "https://meet.google.com/abc-defg-hij?authuser=1&hs=122"},
		{"meet with trailing text", "Join https://meet.google.com/abc-defg-hij now", "https://meet.google.com/abc-defg-hij"},
		{"meet inside markdown", "[join](https://meet.google.com/abc-defg-hij)", "https://meet.google.com/abc-defg-hij"},
		{"zoom j", "https://zoom.us/j/9876543210", "https://zoom.us/j/9876543210"},
		{"zoom subdomain w", "https://us02web.zoom.us/w/12345?pwd=x", "https://us02web.zoom.us/w/12345?pwd=x"},
		{"zoom trailing punctuation", "https://zoom.us/j/123.", "https://zoom.us/j/123."},
		{"teams microsoft", "https://teams.microsoft.com/l/meetup-join/abc/0?context=xyz", "https://teams.microsoft.com/l/meetup-join/abc/0?context=xyz"},
		{"teams live", "https://teams.live.com/l/meetup-join/abc/0", "https://teams.live.com/l/meetup-join/abc/0"},
		{"webex meet", "https://acme.webex.com/meet/jane", "https://acme.webex.com/meet/jane"},
		{"webex join", "https://webex.com/join/123456", "https://webex.com/join/123456"},
		{"no link", "Building 4, Room 12", ""},
		{"empty", "", ""},
		{"lookalike domain rejected", "https://notzoom.us/j/1", ""},
		{"http variant rejected", "http://meet.google.com/abc-defg-hij", ""},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := findMeetingURL(tc.in); got != tc.want {
				t.Fatalf("findMeetingURL(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// ---------- Normalize ----------

func TestNormalize(t *testing.T) {
	start := at(t, "2026-01-02T10:00:00Z")
	end := at(t, "2026-01-02T10:30:00Z")

	ev := &gcal.Event{
		Id:        "evt-1",
		Summary:   "Standup",
		Start:     &gcal.EventDateTime{DateTime: "2026-01-02T10:00:00Z"},
		End:       &gcal.EventDateTime{DateTime: "2026-01-02T10:30:00Z"},
		Location:  "https://meet.google.com/abc-defg-hij",
		HtmlLink:  "https://calendar.google.com/event?eid=1",
		Status:    "confirmed",
		EventType: "default",
		Attendees: []*gcal.EventAttendee{{Self: true, ResponseStatus: "accepted"}},
	}

	got := Normalize(ev)
	if got.ID != "evt-1" || got.Title != "Standup" {
		t.Fatalf("identity fields wrong: %+v", got)
	}
	if !got.Start.Equal(start) || !got.End.Equal(end) {
		t.Fatalf("times wrong: %v..%v", got.Start, got.End)
	}
	if got.MeetingURL != "https://meet.google.com/abc-defg-hij" {
		t.Errorf("MeetingURL = %q", got.MeetingURL)
	}
	if got.SelfStatus != "accepted" {
		t.Errorf("SelfStatus = %q", got.SelfStatus)
	}
	if got.AllDay {
		t.Error("AllDay should be false")
	}
	if got.Duration() != 30*time.Minute {
		t.Errorf("Duration = %v", got.Duration())
	}
}

func TestNormalizeDefaults(t *testing.T) {
	got := Normalize(&gcal.Event{
		Id:    "evt-2",
		Start: &gcal.EventDateTime{DateTime: "2026-01-02T10:00:00Z"},
	})
	if got.Title != "(No title)" {
		t.Errorf("Title = %q, want (No title)", got.Title)
	}
	if !got.End.Equal(got.Start) {
		t.Errorf("End should default to Start, got %v", got.End)
	}

	if z := Normalize(nil); !z.IsZero() {
		t.Errorf("Normalize(nil) = %+v, want zero", z)
	}
}

func TestNormalizeAllDay(t *testing.T) {
	ev := &gcal.Event{
		Id:    "evt-3",
		Start: &gcal.EventDateTime{Date: "2026-01-02"},
		End:   &gcal.EventDateTime{Date: "2026-01-03"},
	}
	got := Normalize(ev)
	if !got.AllDay {
		t.Fatal("AllDay should be true")
	}
	if ShouldNotify(ev) {
		t.Error("all-day events must not notify")
	}
}

func TestNormalizeAllFilters(t *testing.T) {
	items := []*gcal.Event{
		{Id: "a", Summary: "A", Start: &gcal.EventDateTime{DateTime: "2026-01-02T10:00:00Z"}},
		{Id: "b", Summary: "B", Status: "cancelled", Start: &gcal.EventDateTime{DateTime: "2026-01-02T11:00:00Z"}},
		{Id: "c", Summary: "C", Start: &gcal.EventDateTime{Date: "2026-01-02"}},
		{Id: "d", Summary: "D", Start: &gcal.EventDateTime{DateTime: "2026-01-02T12:00:00Z"}},
	}
	got := NormalizeAll(items)
	if len(got) != 2 {
		t.Fatalf("got %d events, want 2: %+v", len(got), got)
	}
	if got[0].ID != "a" || got[1].ID != "d" {
		t.Fatalf("unexpected events: %+v", got)
	}
}

func TestEventHelpers(t *testing.T) {
	start := at(t, "2026-01-02T10:00:00Z")
	end := start.Add(30 * time.Minute)
	ev := Event{ID: "x", Start: start, End: end}

	if ev.InProgress(start.Add(-time.Minute)) {
		t.Error("should not be in progress before start")
	}
	if !ev.InProgress(start) {
		t.Error("should be in progress at start")
	}
	if !ev.InProgress(end.Add(-time.Second)) {
		t.Error("should be in progress just before end")
	}
	if ev.InProgress(end) {
		t.Error("should not be in progress at end")
	}

	bad := Event{Start: end, End: start}
	if bad.Duration() != 0 {
		t.Errorf("negative duration should clamp to 0, got %v", bad.Duration())
	}
	if !(Event{}).IsZero() {
		t.Error("zero event should report zero")
	}
}

// ---------- API client ----------

func TestListUpcomingEventsQueryParameters(t *testing.T) {
	var gotQuery map[string][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		if !strings.HasSuffix(r.URL.Path, "/calendars/primary/events") {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"items": []map[string]any{
				{
					"id":          "evt-1",
					"summary":     "Standup",
					"status":      "confirmed",
					"start":       map[string]any{"dateTime": "2026-01-02T10:00:00Z"},
					"end":         map[string]any{"dateTime": "2026-01-02T10:30:00Z"},
					"hangoutLink": "https://meet.google.com/abc-defg-hij",
				},
			},
		})
	}))
	defer srv.Close()

	service, err := gcal.NewService(context.Background(),
		option.WithEndpoint(srv.URL+"/"),
		option.WithoutAuthentication(),
	)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	fixedNow := at(t, "2026-01-02T09:00:00Z")
	c := NewClientFromService(service)
	c.Now = func() time.Time { return fixedNow }

	events, err := c.ListUpcomingEvents(context.Background(), "primary")
	if err != nil {
		t.Fatalf("ListUpcomingEvents: %v", err)
	}
	if len(events) != 1 || events[0].Id != "evt-1" {
		t.Fatalf("unexpected events: %+v", events)
	}

	checks := map[string]string{
		"singleEvents": "true",
		"orderBy":      "startTime",
		"timeMin":      fixedNow.Add(-Lookbehind).Format(time.RFC3339),
		"timeMax":      fixedNow.Add(Lookahead).Format(time.RFC3339),
		"maxResults":   "250",
	}
	for key, want := range checks {
		values, ok := gotQuery[key]
		if !ok {
			t.Errorf("missing query param %q", key)
			continue
		}
		if values[0] != want {
			t.Errorf("%s = %q, want %q", key, values[0], want)
		}
	}
}

func TestListUpcomingEventsDefaultCalendarID(t *testing.T) {
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer srv.Close()

	service, err := gcal.NewService(context.Background(),
		option.WithEndpoint(srv.URL+"/"),
		option.WithoutAuthentication(),
	)
	if err != nil {
		t.Fatal(err)
	}
	c := NewClientFromService(service)
	if _, err := c.ListUpcomingEvents(context.Background(), ""); err != nil {
		t.Fatalf("ListUpcomingEvents: %v", err)
	}
	if !strings.Contains(path, "/calendars/primary/events") {
		t.Fatalf("empty calendar ID should default to primary, got path %q", path)
	}
}

func TestListUpcomingEventsAPIError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":401,"message":"Invalid Credentials"}}`))
	}))
	defer srv.Close()

	service, err := gcal.NewService(context.Background(),
		option.WithEndpoint(srv.URL+"/"),
		option.WithoutAuthentication(),
	)
	if err != nil {
		t.Fatal(err)
	}
	c := NewClientFromService(service)
	if _, err := c.ListUpcomingEvents(context.Background(), "primary"); err == nil {
		t.Fatal("expected an error for HTTP 401")
	}
}

func TestNewClientRequiresTokenSource(t *testing.T) {
	if _, err := NewClient(context.Background(), nil); err == nil {
		t.Fatal("expected error for nil token source")
	}
}

func TestParseAPITime(t *testing.T) {
	ts, err := ParseAPITime("2026-01-02T10:00:00Z")
	if err != nil {
		t.Fatalf("ParseAPITime: %v", err)
	}
	if !ts.Equal(at(t, "2026-01-02T10:00:00Z")) {
		t.Fatalf("parsed %v", ts)
	}
	if _, err := ParseAPITime("not-a-time"); err == nil {
		t.Fatal("expected error")
	}
}
