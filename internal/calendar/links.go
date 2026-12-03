package calendar

import (
	"regexp"
	"time"

	gcal "google.golang.org/api/calendar/v3"
)

// meetingURLPatterns are scanned, in order, over Location and then Description.
var meetingURLPatterns = []*regexp.Regexp{
	// Google Meet
	regexp.MustCompile(`https://meet\.google\.com/[a-z]{3}-[a-z]{4}-[a-z]{3}(?:\?[^\s"<>]*)?`),
	// Zoom
	regexp.MustCompile(`https://(?:[a-zA-Z0-9-]+\.)?zoom\.us/[jw]/[^\s"<>]+`),
	// Microsoft Teams
	regexp.MustCompile(`https://teams\.(?:microsoft|live)\.com/l/meetup-join/[^\s"<>]+`),
	// Webex
	regexp.MustCompile(`https://(?:[a-zA-Z0-9-]+\.)?webex\.com/(?:meet|join)/[^\s"<>]+`),
}

// ExtractMeetingURL resolves the URL a notification should open, using this
// priority order:
//
//  1. conferenceData video entry point
//  2. hangoutLink
//  3. Google Meet / Zoom / Teams / Webex URL in Location, then Description
//  4. the event's htmlLink
//
// An API event is accepted; neither argument may be nil-safe-required.
func ExtractMeetingURL(ev *gcal.Event) string {
	if ev == nil {
		return ""
	}
	if url := conferenceVideoURL(ev); url != "" {
		return url
	}
	if ev.HangoutLink != "" {
		return ev.HangoutLink
	}
	for _, text := range []string{ev.Location, ev.Description} {
		if url := findMeetingURL(text); url != "" {
			return url
		}
	}
	return ev.HtmlLink
}

// conferenceVideoURL picks the first conference entry point of type "video".
func conferenceVideoURL(ev *gcal.Event) string {
	if ev.ConferenceData == nil {
		return ""
	}
	for _, ep := range ev.ConferenceData.EntryPoints {
		if ep == nil {
			continue
		}
		if ep.EntryPointType == "video" && ep.Uri != "" {
			return ep.Uri
		}
	}
	return ""
}

// findMeetingURL returns the first supported meeting URL inside text.
//
// Patterns are tried in priority order (Meet, Zoom, Teams, Webex) so a Meet link
// always wins over a Zoom link when both appear in the same field.
func findMeetingURL(text string) string {
	if text == "" {
		return ""
	}
	for _, pattern := range meetingURLPatterns {
		if match := pattern.FindString(text); match != "" {
			return match
		}
	}
	return ""
}

// ParseAPITime parses the RFC3339 timestamps returned by the Calendar API.
func parseAPITime(value string) (time.Time, error) {
	return time.Parse(time.RFC3339, value)
}

// ParseAPITime is the exported form used outside the package.
func ParseAPITime(value string) (time.Time, error) { return parseAPITime(value) }
