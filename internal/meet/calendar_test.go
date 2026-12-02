package meet

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return fn(req) }

func TestCalendarCreatesOnceWaitsForMeetAndReschedules(t *testing.T) {
	const id = "06a8f0b0ff2483"
	const link = "https://meet.google.com/abc-defg-hij"
	start := time.Date(2026, time.December, 2, 13, 0, 0, 0, time.UTC)
	end := start.Add(30 * time.Minute)
	move := start.Add(time.Hour)
	var stored event
	var posts, patches, deletes, refreshes int
	reply := func(code int, value any) (*http.Response, error) {
		data, _ := json.Marshal(value)
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(string(data)))}, nil
	}
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "oauth2.googleapis.com" {
			refreshes++
			if err := req.ParseForm(); err != nil || req.Form.Get("grant_type") != "refresh_token" || req.Form.Get("refresh_token") != "offline" {
				t.Fatalf("bad refresh token exchange: %v", err)
			}
			return reply(http.StatusOK, map[string]any{"access_token": "access", "expires_in": 3600})
		}
		if req.URL.Host != "www.googleapis.com" || req.Header.Get("Authorization") != "Bearer access" ||
			!strings.HasPrefix(req.URL.Path, "/calendar/v3/calendars/primary/events") {
			t.Fatalf("bad Calendar API request: %s %s", req.Method, req.URL)
		}
		switch req.Method {
		case http.MethodGet:
			if stored.ID == "" {
				return reply(http.StatusNotFound, nil)
			}
			stored.HangoutLink = link
			return reply(http.StatusOK, stored)
		case http.MethodPost:
			posts++
			if err := json.NewDecoder(req.Body).Decode(&stored); err != nil || stored.ID != id ||
				stored.Start.DateTime != start || stored.End.DateTime != end || req.URL.Query().Get("conferenceDataVersion") != "1" ||
				stored.ConferenceData.CreateRequest.Solution.Type != "hangoutsMeet" {
				t.Fatalf("event creation: %+v (%v)", stored, err)
			}
			return reply(http.StatusOK, stored)
		case http.MethodPatch:
			patches++
			if err := json.NewDecoder(req.Body).Decode(&stored); err != nil || stored.Start.DateTime != move || stored.HangoutLink != link {
				t.Fatalf("event update: %+v (%v)", stored, err)
			}
			return reply(http.StatusOK, stored)
		case http.MethodDelete:
			deletes++
			return reply(http.StatusNoContent, nil)
		}
		t.Fatalf("unexpected Calendar method %s", req.Method)
		return nil, nil
	})}
	calendar := &Calendar{HTTP: client, ID: "primary", ClientID: "test", ClientSecret: "test", RefreshToken: "offline"}
	ctx := t.Context()
	if got, err := calendar.Schedule(ctx, id, start, end); err != nil || got != "" {
		t.Fatalf("pending Meet link: %q (%v)", got, err)
	}
	if got, err := calendar.Schedule(ctx, id, start, end); err != nil || got != link {
		t.Fatalf("resolved Meet link: %q (%v)", got, err)
	}
	if got, err := calendar.Schedule(ctx, id, move, move.Add(30*time.Minute)); err != nil || got != link {
		t.Fatalf("updated Meet link: %q (%v)", got, err)
	}
	if err := calendar.Unschedule(ctx, id); err != nil || posts != 1 || patches != 1 || deletes != 1 || refreshes != 1 {
		t.Fatalf("Calendar calls: posts %d, patches %d, deletes %d, refreshes %d (%v)", posts, patches, deletes, refreshes, err)
	}
}
