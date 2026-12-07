package provider

// google_calendar.go exposes per-user Google Calendar event operations (list,
// create, update, delete) backed by the signed-in caller's KMS-sealed Google
// OAuth credential (google_user.go).

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"time"

	"zap-proto.io/zip"
)

// Package var (not const) so tests can point Calendar API calls at an httptest server.
var googleUserCalendarAPIBase = "https://www.googleapis.com/calendar/v3"

const (
	googleCalendarDefaultMaxResults = 25
	googleCalendarMaxResults        = 100
)

// ── wire types ───────────────────────────────────────────────────────────────

// googleCalendarAttendee is one attendee invited to a Google Calendar event.
type googleCalendarAttendee struct {
	// Email is the attendee's email address.
	Email string `json:"email"`
	// DisplayName is the attendee's display name when present.
	DisplayName string `json:"displayName,omitempty"`
	// ResponseStatus is the attendee's RSVP state ("needsAction", "declined", "tentative", or "accepted").
	ResponseStatus string `json:"responseStatus,omitempty"`
}

// googleCalendarEvent describes one event on the caller's Google Calendar.
type googleCalendarEvent struct {
	// ID is Google Calendar's event identifier.
	ID string `json:"id"`
	// Status is the event status ("confirmed", "tentative", or "cancelled").
	Status string `json:"status,omitempty"`
	// Summary is the event title.
	Summary string `json:"summary"`
	// Description is the event description or notes.
	Description string `json:"description,omitempty"`
	// Location is the event location or meeting link.
	Location string `json:"location,omitempty"`
	// Start is the event start timestamp (RFC 3339) or YYYY-MM-DD for all-day events.
	Start string `json:"start"`
	// End is the event end timestamp (RFC 3339) or YYYY-MM-DD for all-day events.
	End string `json:"end"`
	// TimeZone is the IANA time zone recorded on the event start when present.
	TimeZone string `json:"timeZone,omitempty"`
	// HTMLLink is the Google Calendar browser link for the event.
	HTMLLink string `json:"htmlLink,omitempty"`
	// Organizer is the organizer's email address when present.
	Organizer string `json:"organizer,omitempty"`
	// Attendees are the invited event attendees.
	Attendees []googleCalendarAttendee `json:"attendees,omitempty"`
	// Created is when the event was created, RFC 3339 UTC.
	Created string `json:"created,omitempty"`
	// Updated is when the event was last modified, RFC 3339 UTC.
	Updated string `json:"updated,omitempty"`
}

// googleCalendarListEventsIn filters events on one of the caller's Google Calendars.
type googleCalendarListEventsIn struct {
	// CalendarID selects which calendar to query (defaults to "primary").
	CalendarID string `json:"calendarId"`
	// TimeMin is an optional RFC 3339 lower bound (inclusive) for event end times.
	TimeMin string `json:"timeMin"`
	// TimeMax is an optional RFC 3339 upper bound (exclusive) for event start times.
	TimeMax string `json:"timeMax"`
	// Q is an optional free-text search query across summary, description, location, and attendees.
	Q string `json:"q"`
	// MaxResults caps how many events are returned per page (1-100, default 25).
	MaxResults int `json:"maxResults"`
	// PageToken continues listing from the previous response's nextPageToken.
	PageToken string `json:"pageToken"`
}

// googleCalendarListEventsOut is one page of Google Calendar events.
type googleCalendarListEventsOut struct {
	// CalendarID is the resolved calendar ID that was queried.
	CalendarID string `json:"calendarId"`
	// Events are the matching events ordered by start time. Never null.
	Events []googleCalendarEvent `json:"events"`
	// NextPageToken continues this listing; empty when there are no more pages.
	NextPageToken string `json:"nextPageToken,omitempty"`
}

// googleCalendarCreateEventIn creates an event on the caller's Google Calendar.
type googleCalendarCreateEventIn struct {
	// CalendarID selects which calendar to create the event in (defaults to "primary").
	CalendarID string `json:"calendarId,omitempty" url:"-"`
	// Summary is the event title (required).
	Summary string `json:"summary" url:"-"`
	// Description is an optional event description.
	Description string `json:"description,omitempty" url:"-"`
	// Location is an optional event location.
	Location string `json:"location,omitempty" url:"-"`
	// Start is the event start time as an RFC 3339 timestamp (e.g. "2026-12-08T10:00:00Z") or "YYYY-MM-DD" for an all-day event (required).
	Start string `json:"start" url:"-"`
	// End is the event end time as an RFC 3339 timestamp or "YYYY-MM-DD" for an all-day event (required).
	End string `json:"end" url:"-"`
	// TimeZone is an optional IANA time zone (e.g. "America/Los_Angeles").
	TimeZone string `json:"timeZone,omitempty" url:"-"`
	// Attendees is an optional list of attendee email addresses to invite.
	Attendees []string `json:"attendees,omitempty" url:"-"`
}

// googleCalendarUpdateEventIn patches fields of an existing Google Calendar event.
type googleCalendarUpdateEventIn struct {
	// ID is the Google Calendar event ID from the :id path parameter.
	ID string `json:"id"`
	// CalendarID selects which calendar holds the event (defaults to "primary").
	CalendarID string `json:"calendarId,omitempty" url:"-"`
	// Summary updates the event title when present.
	Summary *string `json:"summary,omitempty" url:"-"`
	// Description updates the event description when present.
	Description *string `json:"description,omitempty" url:"-"`
	// Location updates the event location when present.
	Location *string `json:"location,omitempty" url:"-"`
	// Start updates the event start time (RFC 3339 or YYYY-MM-DD) when non-empty.
	Start string `json:"start,omitempty" url:"-"`
	// End updates the event end time (RFC 3339 or YYYY-MM-DD) when non-empty.
	End string `json:"end,omitempty" url:"-"`
	// TimeZone is an optional IANA time zone applied to updated start/end timestamps.
	TimeZone string `json:"timeZone,omitempty" url:"-"`
	// Attendees replaces the event attendee email list when present.
	Attendees *[]string `json:"attendees,omitempty" url:"-"`
}

// googleCalendarDeleteEventIn deletes or cancels one Google Calendar event.
type googleCalendarDeleteEventIn struct {
	// ID is the Google Calendar event ID from the :id path parameter.
	ID string `json:"id"`
	// CalendarID selects which calendar holds the event (defaults to "primary").
	CalendarID string `json:"calendarId"`
}

// googleCalendarDeleteEventOut confirms deletion of a Google Calendar event.
type googleCalendarDeleteEventOut struct {
	// Deleted is true once Google Calendar accepted the deletion.
	Deleted bool `json:"deleted"`
	// ID is the deleted event identifier.
	ID string `json:"id"`
	// CalendarID is the calendar ID from which the event was deleted.
	CalendarID string `json:"calendarId"`
}

// ── Calendar API decode & helper shapes ──────────────────────────────────────

type calendarDateTime struct {
	Date     string `json:"date,omitempty"`
	DateTime string `json:"dateTime,omitempty"`
	TimeZone string `json:"timeZone,omitempty"`
}

type calendarEventPayload struct {
	ID          string           `json:"id"`
	Status      string           `json:"status"`
	Summary     string           `json:"summary"`
	Description string           `json:"description"`
	Location    string           `json:"location"`
	HTMLLink    string           `json:"htmlLink"`
	Created     string           `json:"created"`
	Updated     string           `json:"updated"`
	Start       calendarDateTime `json:"start"`
	End         calendarDateTime `json:"end"`
	Organizer   *struct {
		Email string `json:"email"`
	} `json:"organizer"`
	Attendees []struct {
		Email          string `json:"email"`
		DisplayName    string `json:"displayName"`
		ResponseStatus string `json:"responseStatus"`
	} `json:"attendees"`
}

func (p calendarEventPayload) toEvent() googleCalendarEvent {
	start := p.Start.DateTime
	if start == "" {
		start = p.Start.Date
	}
	end := p.End.DateTime
	if end == "" {
		end = p.End.Date
	}
	tz := p.Start.TimeZone
	if tz == "" {
		tz = p.End.TimeZone
	}
	ev := googleCalendarEvent{
		ID:          p.ID,
		Status:      p.Status,
		Summary:     p.Summary,
		Description: p.Description,
		Location:    p.Location,
		Start:       start,
		End:         end,
		TimeZone:    tz,
		HTMLLink:    p.HTMLLink,
		Created:     p.Created,
		Updated:     p.Updated,
	}
	if p.Organizer != nil {
		ev.Organizer = p.Organizer.Email
	}
	for _, a := range p.Attendees {
		ev.Attendees = append(ev.Attendees, googleCalendarAttendee{
			Email:          a.Email,
			DisplayName:    a.DisplayName,
			ResponseStatus: a.ResponseStatus,
		})
	}
	return ev
}

func normalizeCalendarID(raw string) (string, error) {
	calID := strings.TrimSpace(raw)
	if calID == "" {
		return "primary", nil
	}
	if len(calID) > 256 || strings.ContainsAny(calID, " \t\r\n/\\?#") {
		return "", zip.ErrBadRequest("google calendar: invalid calendarId")
	}
	return calID, nil
}

func parseCalendarBound(raw, tz, field string) (calendarDateTime, time.Time, bool, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return calendarDateTime{}, time.Time{}, false, zip.ErrBadRequest(fmt.Sprintf("google calendar: %s is required", field))
	}
	if len(v) == len("2006-01-02") {
		t, err := time.Parse("2006-01-02", v)
		if err != nil {
			return calendarDateTime{}, time.Time{}, false, zip.ErrBadRequest(fmt.Sprintf("google calendar: %s must be RFC 3339 or YYYY-MM-DD", field))
		}
		return calendarDateTime{Date: v}, t, true, nil
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return calendarDateTime{}, time.Time{}, false, zip.ErrBadRequest(fmt.Sprintf("google calendar: %s must be RFC 3339 or YYYY-MM-DD", field))
	}
	dt := calendarDateTime{DateTime: v}
	if tz = strings.TrimSpace(tz); tz != "" {
		dt.TimeZone = tz
	}
	return dt, t, false, nil
}

func normalizeCalendarAttendees(list []string) ([]map[string]string, error) {
	out := make([]map[string]string, 0, len(list))
	for _, raw := range list {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		a, err := mail.ParseAddress(raw)
		if err != nil || strings.Count(a.Address, "@") != 1 {
			return nil, zip.ErrBadRequest(fmt.Sprintf("google calendar: invalid attendee email %q", raw))
		}
		out = append(out, map[string]string{"email": a.Address})
	}
	return out, nil
}

// ── handlers ─────────────────────────────────────────────────────────────────

// googleCalendarListEvents lists upcoming or matching events on the signed-in
// caller's Google Calendar (defaulting to the "primary" calendar).
//
// Example: {"calendarId":"primary","timeMin":"2026-12-07T00:00:00Z","maxResults":20}
// Response: {"calendarId":"primary","events":[{"id":"ev1","status":"confirmed","summary":"Design Review","start":"2026-12-08T17:00:00Z","end":"2026-12-08T18:00:00Z","htmlLink":"https://calendar.google.com/event?eid=ev1"}]}
func (o ops) googleCalendarListEvents(ctx context.Context, in *googleCalendarListEventsIn) (*googleCalendarListEventsOut, error) {
	org, user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	calID, err := normalizeCalendarID(in.CalendarID)
	if err != nil {
		return nil, err
	}
	maxResults := in.MaxResults
	if maxResults <= 0 {
		maxResults = googleCalendarDefaultMaxResults
	}
	if maxResults > googleCalendarMaxResults {
		maxResults = googleCalendarMaxResults
	}

	params := url.Values{
		"singleEvents": {"true"},
		"orderBy":      {"startTime"},
		"maxResults":   {strconv.Itoa(maxResults)},
	}
	if tm := strings.TrimSpace(in.TimeMin); tm != "" {
		if _, parseErr := time.Parse(time.RFC3339, tm); parseErr != nil {
			return nil, zip.ErrBadRequest("google calendar: timeMin must be RFC 3339")
		}
		params.Set("timeMin", tm)
	}
	if tm := strings.TrimSpace(in.TimeMax); tm != "" {
		if _, parseErr := time.Parse(time.RFC3339, tm); parseErr != nil {
			return nil, zip.ErrBadRequest("google calendar: timeMax must be RFC 3339")
		}
		params.Set("timeMax", tm)
	}
	if q := strings.TrimSpace(in.Q); q != "" {
		params.Set("q", q)
	}
	if pt := strings.TrimSpace(in.PageToken); pt != "" {
		params.Set("pageToken", pt)
	}

	endpoint := fmt.Sprintf("%s/calendars/%s/events?%s",
		strings.TrimRight(googleUserCalendarAPIBase, "/"), url.PathEscape(calID), params.Encode())

	out := googleCalendarListEventsOut{
		CalendarID: calID,
		Events:     []googleCalendarEvent{},
	}
	err = withGoogleUserToken(ctx, o.s, org, user, hasGoogleCalendarRead, "Google Calendar read", func(tok, _ string) (int, error) {
		status, raw, reqErr := googleWorkspaceDo(ctx, http.MethodGet, endpoint, tok, "", nil, 4<<20)
		if reqErr != nil {
			return status, reqErr
		}
		if status != http.StatusOK {
			return status, mapGoogleAPIError("google calendar", "list events", status, raw)
		}
		var resp struct {
			Items         []calendarEventPayload `json:"items"`
			NextPageToken string                 `json:"nextPageToken"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return status, zip.Errorf(http.StatusBadGateway, "google calendar list events: decode failed")
		}
		events := make([]googleCalendarEvent, 0, len(resp.Items))
		for _, item := range resp.Items {
			events = append(events, item.toEvent())
		}
		out.Events = events
		out.NextPageToken = resp.NextPageToken
		return status, nil
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// googleCalendarCreateEvent creates a new event on the signed-in caller's
// Google Calendar and records the mutation in the audit trail.
//
// Example: {"calendarId":"primary","summary":"Design Review","start":"2026-12-08T17:00:00Z","end":"2026-12-08T18:00:00Z","attendees":["bob@example.com"]}
// Response: {"id":"ev1","status":"confirmed","summary":"Design Review","start":"2026-12-08T17:00:00Z","end":"2026-12-08T18:00:00Z","attendees":[{"email":"bob@example.com","responseStatus":"needsAction"}]}
func (o ops) googleCalendarCreateEvent(ctx context.Context, in *googleCalendarCreateEventIn) (*googleCalendarEvent, error) {
	org, user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	calID, err := normalizeCalendarID(in.CalendarID)
	if err != nil {
		return nil, err
	}
	summary := strings.TrimSpace(in.Summary)
	if summary == "" {
		return nil, zip.ErrBadRequest("google calendar: summary is required")
	}
	startDT, startTime, startAllDay, err := parseCalendarBound(in.Start, in.TimeZone, "start")
	if err != nil {
		return nil, err
	}
	endDT, endTime, endAllDay, err := parseCalendarBound(in.End, in.TimeZone, "end")
	if err != nil {
		return nil, err
	}
	if startAllDay != endAllDay {
		return nil, zip.ErrBadRequest("google calendar: start and end must both be RFC 3339 timestamps or both be YYYY-MM-DD dates")
	}
	if endTime.Before(startTime) || (!startAllDay && !endTime.After(startTime)) {
		return nil, zip.ErrBadRequest("google calendar: end must be after start")
	}
	attendees, err := normalizeCalendarAttendees(in.Attendees)
	if err != nil {
		return nil, err
	}

	reqBody := map[string]any{
		"summary": summary,
		"start":   startDT,
		"end":     endDT,
	}
	if desc := strings.TrimSpace(in.Description); desc != "" {
		reqBody["description"] = desc
	}
	if loc := strings.TrimSpace(in.Location); loc != "" {
		reqBody["location"] = loc
	}
	if len(attendees) > 0 {
		reqBody["attendees"] = attendees
	}
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "google calendar: encode event: %v", err)
	}
	endpoint := fmt.Sprintf("%s/calendars/%s/events",
		strings.TrimRight(googleUserCalendarAPIBase, "/"), url.PathEscape(calID))

	var out googleCalendarEvent
	err = withGoogleUserToken(ctx, o.s, org, user, hasGoogleCalendarWrite, "Google Calendar write", func(tok, _ string) (int, error) {
		status, raw, reqErr := googleWorkspaceDo(ctx, http.MethodPost, endpoint, tok, "application/json", bytes.NewReader(payload), 1<<20)
		if reqErr != nil {
			return status, reqErr
		}
		if status != http.StatusOK && status != http.StatusCreated {
			return status, mapGoogleAPIError("google calendar", "create event", status, raw)
		}
		var resp calendarEventPayload
		if err := json.Unmarshal(raw, &resp); err != nil {
			return status, zip.Errorf(http.StatusBadGateway, "google calendar create event: decode failed")
		}
		out = resp.toEvent()
		return status, nil
	})
	if err != nil {
		return nil, err
	}
	recordGoogleWorkspaceWrite(ctx, o.s, org, user, "provider.google_calendar.create_event", "google_calendar_event", out.ID, map[string]any{
		"calendarId": calID,
		"summary":    out.Summary,
	})
	return &out, nil
}

// googleCalendarUpdateEvent updates one or more fields of an existing event on
// the signed-in caller's Google Calendar.
//
// Example: {"id":"ev1","summary":"Design Review (Moved)","start":"2026-12-08T18:00:00Z","end":"2026-12-08T19:00:00Z"}
// Response: {"id":"ev1","status":"confirmed","summary":"Design Review (Moved)","start":"2026-12-08T18:00:00Z","end":"2026-12-08T19:00:00Z"}
func (o ops) googleCalendarUpdateEvent(ctx context.Context, in *googleCalendarUpdateEventIn) (*googleCalendarEvent, error) {
	org, user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	eventID := strings.TrimSpace(in.ID)
	if !validGoogleID(eventID) {
		return nil, zip.ErrBadRequest("google calendar: valid event id is required")
	}
	calID, err := normalizeCalendarID(in.CalendarID)
	if err != nil {
		return nil, err
	}

	patch := map[string]any{}
	if in.Summary != nil {
		s := strings.TrimSpace(*in.Summary)
		if s == "" {
			return nil, zip.ErrBadRequest("google calendar: summary cannot be empty")
		}
		patch["summary"] = s
	}
	if in.Description != nil {
		patch["description"] = *in.Description
	}
	if in.Location != nil {
		patch["location"] = *in.Location
	}
	if strings.TrimSpace(in.Start) != "" {
		dt, _, _, parseErr := parseCalendarBound(in.Start, in.TimeZone, "start")
		if parseErr != nil {
			return nil, parseErr
		}
		patch["start"] = dt
	}
	if strings.TrimSpace(in.End) != "" {
		dt, _, _, parseErr := parseCalendarBound(in.End, in.TimeZone, "end")
		if parseErr != nil {
			return nil, parseErr
		}
		patch["end"] = dt
	}
	if in.Attendees != nil {
		attendees, attErr := normalizeCalendarAttendees(*in.Attendees)
		if attErr != nil {
			return nil, attErr
		}
		patch["attendees"] = attendees
	}
	if len(patch) == 0 {
		return nil, zip.ErrBadRequest("google calendar: at least one field to update is required")
	}

	payload, err := json.Marshal(patch)
	if err != nil {
		return nil, zip.Errorf(http.StatusInternalServerError, "google calendar: encode patch: %v", err)
	}
	endpoint := fmt.Sprintf("%s/calendars/%s/events/%s",
		strings.TrimRight(googleUserCalendarAPIBase, "/"), url.PathEscape(calID), url.PathEscape(eventID))

	var out googleCalendarEvent
	err = withGoogleUserToken(ctx, o.s, org, user, hasGoogleCalendarWrite, "Google Calendar write", func(tok, _ string) (int, error) {
		status, raw, reqErr := googleWorkspaceDo(ctx, http.MethodPatch, endpoint, tok, "application/json", bytes.NewReader(payload), 1<<20)
		if reqErr != nil {
			return status, reqErr
		}
		if status != http.StatusOK {
			return status, mapGoogleAPIError("google calendar", "update event", status, raw)
		}
		var resp calendarEventPayload
		if err := json.Unmarshal(raw, &resp); err != nil {
			return status, zip.Errorf(http.StatusBadGateway, "google calendar update event: decode failed")
		}
		out = resp.toEvent()
		return status, nil
	})
	if err != nil {
		return nil, err
	}
	recordGoogleWorkspaceWrite(ctx, o.s, org, user, "provider.google_calendar.update_event", "google_calendar_event", out.ID, map[string]any{
		"calendarId": calID,
	})
	return &out, nil
}

// googleCalendarDeleteEvent deletes or cancels an event from the signed-in
// caller's Google Calendar.
//
// Example: {"id":"ev1","calendarId":"primary"}
// Response: {"deleted":true,"id":"ev1","calendarId":"primary"}
func (o ops) googleCalendarDeleteEvent(ctx context.Context, in *googleCalendarDeleteEventIn) (*googleCalendarDeleteEventOut, error) {
	org, user, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	eventID := strings.TrimSpace(in.ID)
	if !validGoogleID(eventID) {
		return nil, zip.ErrBadRequest("google calendar: valid event id is required")
	}
	calID, err := normalizeCalendarID(in.CalendarID)
	if err != nil {
		return nil, err
	}

	endpoint := fmt.Sprintf("%s/calendars/%s/events/%s",
		strings.TrimRight(googleUserCalendarAPIBase, "/"), url.PathEscape(calID), url.PathEscape(eventID))

	err = withGoogleUserToken(ctx, o.s, org, user, hasGoogleCalendarWrite, "Google Calendar write", func(tok, _ string) (int, error) {
		status, raw, reqErr := googleWorkspaceDo(ctx, http.MethodDelete, endpoint, tok, "", nil, 1<<20)
		if reqErr != nil {
			return status, reqErr
		}
		if status != http.StatusNoContent && status != http.StatusOK {
			return status, mapGoogleAPIError("google calendar", "delete event", status, raw)
		}
		return status, nil
	})
	if err != nil {
		return nil, err
	}
	recordGoogleWorkspaceWrite(ctx, o.s, org, user, "provider.google_calendar.delete_event", "google_calendar_event", eventID, map[string]any{
		"calendarId": calID,
	})
	return &googleCalendarDeleteEventOut{
		Deleted:    true,
		ID:         eventID,
		CalendarID: calID,
	}, nil
}
