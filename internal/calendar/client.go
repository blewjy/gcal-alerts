package calendar

import (
	"context"
	"fmt"
	"time"

	"golang.org/x/oauth2"
	gcal "google.golang.org/api/calendar/v3"
	"google.golang.org/api/option"
)

// requestTimeout bounds a single Calendar API call.
const requestTimeout = 30 * time.Second

// Lookahead is how far into the future events are cached.
const Lookahead = 24 * time.Hour

// Lookbehind keeps recently-started meetings visible so the grace window can
// still fire after a sleep/wake cycle.
const Lookbehind = 15 * time.Minute

// maxResults caps the size of a single events.list page set.
const maxResults = 250

// Client wraps the Google Calendar v3 service.
type Client struct {
	srv *gcal.Service
	// Now is the clock seam used by ListUpcomingEvents; defaults to time.Now.
	Now func() time.Time
}

// NewClient builds a Client from a token source.
//
// The token source should be the persisting source from internal/auth so that
// refreshed access tokens are written back to disk.
func NewClient(ctx context.Context, ts oauth2.TokenSource) (*Client, error) {
	if ts == nil {
		return nil, fmt.Errorf("calendar: nil token source")
	}
	srv, err := gcal.NewService(ctx, option.WithTokenSource(ts))
	if err != nil {
		return nil, fmt.Errorf("create calendar service: %w", err)
	}
	return &Client{srv: srv, Now: time.Now}, nil
}

// NewClientFromService wraps an already-constructed API service (tests).
func NewClientFromService(srv *gcal.Service) *Client {
	return &Client{srv: srv, Now: time.Now}
}

// Service exposes the underlying API service (used by `auth status`).
func (c *Client) Service() *gcal.Service { return c.srv }

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// ListUpcomingEvents fetches the next 24 hours of expanded (single) events for
// calendarID, returning both the raw API events and their normalized domain
// equivalents.
func (c *Client) ListUpcomingEvents(ctx context.Context, calendarID string) ([]*gcal.Event, error) {
	if c.srv == nil {
		return nil, fmt.Errorf("calendar: service not initialized")
	}
	if calendarID == "" {
		calendarID = "primary"
	}

	reqCtx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	now := c.now()
	call := c.srv.Events.List(calendarID).
		SingleEvents(true).
		OrderBy("startTime").
		TimeMin(now.Add(-Lookbehind).Format(time.RFC3339)).
		TimeMax(now.Add(Lookahead).Format(time.RFC3339)).
		MaxResults(maxResults).
		Context(reqCtx)

	resp, err := call.Do()
	if err != nil {
		return nil, fmt.Errorf("list events for %q: %w", calendarID, err)
	}
	return resp.Items, nil
}

// FetchUpcoming is ListUpcomingEvents plus filtering/normalization in one call.
func (c *Client) FetchUpcoming(ctx context.Context, calendarID string) ([]Event, error) {
	items, err := c.ListUpcomingEvents(ctx, calendarID)
	if err != nil {
		return nil, err
	}
	return NormalizeAll(items), nil
}
