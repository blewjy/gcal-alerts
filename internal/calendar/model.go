// Package calendar wraps the Google Calendar v3 API and normalizes events into
// a small domain model used by the scheduler.
package calendar

import "time"

// AttendeeStatus is the organizer/attendee response of the current user.
type AttendeeStatus string

// Response statuses reported by the Calendar API.
const (
	StatusAccepted    AttendeeStatus = "accepted"
	StatusTentative   AttendeeStatus = "tentative"
	StatusNeedsAction AttendeeStatus = "needsAction"
	StatusDeclined    AttendeeStatus = "declined"
)

// Event is the normalized domain representation of a calendar event.
type Event struct {
	ID         string
	Title      string
	Start      time.Time
	End        time.Time
	MeetingURL string // Extracted video call link, or fallback HtmlLink
	HtmlLink   string
	Location   string
	Status     string
	AllDay     bool
	EventType  string
	SelfStatus string // accepted, tentative, needsAction, declined, or ""
}

// IsZero reports whether the event carries no identity.
func (e Event) IsZero() bool { return e.ID == "" && e.Start.IsZero() }

// Duration returns the length of the event, never negative.
func (e Event) Duration() time.Duration {
	d := e.End.Sub(e.Start)
	if d < 0 {
		return 0
	}
	return d
}

// InProgress reports whether now falls inside [Start, End).
func (e Event) InProgress(now time.Time) bool {
	return !now.Before(e.Start) && now.Before(e.End)
}
