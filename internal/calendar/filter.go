package calendar

import (
	"google.golang.org/api/calendar/v3"
)

// ShouldNotify implements the "smart meeting filter".
//
// It returns false when the event must never produce a notification:
//  1. nil event
//  2. cancelled
//  3. all-day (no Start.DateTime)
//  4. outOfOffice / workingLocation / focusTime
//  5. the user (attendee.Self) declined the invitation
func ShouldNotify(ev *calendar.Event) bool {
	if ev == nil {
		return false
	}
	if ev.Status == "cancelled" {
		return false
	}
	if ev.Start == nil || ev.Start.DateTime == "" {
		return false
	}
	switch ev.EventType {
	case "outOfOffice", "workingLocation", "focusTime":
		return false
	}
	for _, a := range ev.Attendees {
		if a == nil {
			continue
		}
		if a.Self && a.ResponseStatus == string(StatusDeclined) {
			return false
		}
	}
	return true
}

// SelfResponseStatus returns the current user's response status, walking the
// attendee list for the entry with Self == true.
func SelfResponseStatus(ev *calendar.Event) string {
	if ev == nil {
		return ""
	}
	for _, a := range ev.Attendees {
		if a == nil {
			continue
		}
		if a.Self {
			return a.ResponseStatus
		}
	}
	return ""
}

// Normalize converts an API event into the domain model.
//
// The caller must already have filtered the event with ShouldNotify unless it
// accepts all-day events; AllDay reflects the API shape either way.
func Normalize(ev *calendar.Event) Event {
	if ev == nil {
		return Event{}
	}

	out := Event{
		ID:         ev.Id,
		Title:      ev.Summary,
		HtmlLink:   ev.HtmlLink,
		Location:   ev.Location,
		Status:     ev.Status,
		EventType:  ev.EventType,
		MeetingURL: ExtractMeetingURL(ev),
		SelfStatus: SelfResponseStatus(ev),
	}
	if out.Title == "" {
		out.Title = "(No title)"
	}

	if ev.Start != nil {
		if ev.Start.DateTime != "" {
			if ts, err := parseAPITime(ev.Start.DateTime); err == nil {
				out.Start = ts
			}
		} else if ev.Start.Date != "" {
			out.AllDay = true
			if ts, err := parseAPITime(ev.Start.Date); err == nil {
				out.Start = ts
			}
		}
	}
	if ev.End != nil {
		if ev.End.DateTime != "" {
			if ts, err := parseAPITime(ev.End.DateTime); err == nil {
				out.End = ts
			}
		} else if ev.End.Date != "" {
			if ts, err := parseAPITime(ev.End.Date); err == nil {
				out.End = ts
			}
		}
	}
	if out.End.IsZero() && !out.Start.IsZero() {
		// Defensive: a missing end time should not extend the grace window.
		out.End = out.Start
	}
	return out
}

// NormalizeAll converts and filters a slice of API events.
func NormalizeAll(events []*calendar.Event) []Event {
	out := make([]Event, 0, len(events))
	for _, ev := range events {
		if !ShouldNotify(ev) {
			continue
		}
		out = append(out, Normalize(ev))
	}
	return out
}
