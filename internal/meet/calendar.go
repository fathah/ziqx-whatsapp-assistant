package meet

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"ziqx/whatsapp-assistant/internal/group"
)

type Calendar struct {
	ID, ClientID, ClientSecret, RefreshToken string
	HTTP                                     *http.Client
	mu                                       sync.Mutex
	token                                    string
	expires                                  time.Time
}

type eventTime struct {
	DateTime time.Time `json:"dateTime"`
}

type event struct {
	ID             string          `json:"id,omitempty"`
	Status         string          `json:"status,omitempty"`
	Summary        string          `json:"summary,omitempty"`
	Start          eventTime       `json:"start"`
	End            eventTime       `json:"end"`
	HangoutLink    string          `json:"hangoutLink,omitempty"`
	ConferenceData *conferenceData `json:"conferenceData,omitempty"`
}

type conferenceData struct {
	CreateRequest *conferenceRequest `json:"createRequest,omitempty"`
	EntryPoints   []struct {
		Type string `json:"entryPointType"`
		URI  string `json:"uri"`
	} `json:"entryPoints,omitempty"`
}

type conferenceRequest struct {
	RequestID string `json:"requestId"`
	Solution  struct {
		Type string `json:"type"`
	} `json:"conferenceSolutionKey"`
	Status *struct {
		Code string `json:"statusCode"`
	} `json:"status,omitempty"`
}

func meetConference(id string) *conferenceData {
	request := &conferenceRequest{RequestID: id}
	request.Solution.Type = "hangoutsMeet"
	return &conferenceData{CreateRequest: request}
}

func (e event) conferenceFailed() bool {
	data := e.ConferenceData
	return data != nil && data.CreateRequest != nil && data.CreateRequest.Status != nil &&
		data.CreateRequest.Status.Code == "failure"
}

type calendarStatus int

func (status calendarStatus) Error() string {
	return fmt.Sprintf("Google Calendar returned HTTP %d", status)
}

func (c *Calendar) accessToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && time.Until(c.expires) > 30*time.Second {
		return c.token, nil
	}
	data := url.Values{"grant_type": {"refresh_token"}, "client_id": {c.ClientID},
		"client_secret": {c.ClientSecret}, "refresh_token": {c.RefreshToken}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://oauth2.googleapis.com/token", strings.NewReader(data.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var auth struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := c.do(req, &auth); err != nil {
		return "", fmt.Errorf("Google OAuth refresh: %w", err)
	}
	if auth.AccessToken == "" || auth.ExpiresIn <= 0 {
		return "", errors.New("Google OAuth did not return an access token")
	}
	c.token, c.expires = auth.AccessToken, time.Now().Add(time.Duration(auth.ExpiresIn)*time.Second)
	return c.token, nil
}

func (c *Calendar) do(req *http.Request, result any) error {
	res, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("Google API request failed: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return calendarStatus(res.StatusCode)
	}
	if result == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(result); err != nil {
		return fmt.Errorf("invalid Google API response: %w", err)
	}
	return nil
}

func (c *Calendar) request(ctx context.Context, method, id string, payload, result any) error {
	token, err := c.accessToken(ctx)
	if err != nil {
		return err
	}
	endpoint := "https://www.googleapis.com/calendar/v3/calendars/" + url.PathEscape(c.ID) + "/events"
	if id != "" {
		endpoint += "/" + url.PathEscape(id)
	}
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
		endpoint += "?conferenceDataVersion=1"
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	err = c.do(req, result)
	if errors.Is(err, calendarStatus(http.StatusUnauthorized)) {
		c.mu.Lock()
		if c.token == token {
			c.token = ""
		}
		c.mu.Unlock()
	}
	return err
}

func (c *Calendar) Schedule(ctx context.Context, id string, start, end time.Time) (string, error) {
	var current event
	err := c.request(ctx, http.MethodGet, id, nil, &current)
	if errors.Is(err, calendarStatus(http.StatusNotFound)) {
		newEvent := event{ID: id, Summary: "Google Meet", Start: eventTime{start}, End: eventTime{end},
			ConferenceData: meetConference(id)}
		err = c.request(ctx, http.MethodPost, "", newEvent, &current)
		if errors.Is(err, calendarStatus(http.StatusConflict)) {
			err = c.request(ctx, http.MethodGet, id, nil, &current)
		}
	}
	if errors.Is(err, calendarStatus(http.StatusGone)) || err == nil && current.Status == "cancelled" {
		return "", group.ErrCalendarEventGone
	}
	if err != nil {
		return "", err
	}
	failed := current.conferenceFailed()
	if failed || !current.Start.DateTime.Equal(start) || !current.End.DateTime.Equal(end) {
		update := event{Start: eventTime{start}, End: eventTime{end}}
		if failed {
			var attempt [16]byte
			rand.Read(attempt[:])
			update.ConferenceData = meetConference(hex.EncodeToString(attempt[:]))
		}
		current = event{}
		if err := c.request(ctx, http.MethodPatch, id, update, &current); err != nil {
			return "", err
		}
	}
	if validMeetURL(current.HangoutLink) {
		return current.HangoutLink, nil
	}
	if data := current.ConferenceData; data != nil {
		for _, entry := range data.EntryPoints {
			if entry.Type == "video" && validMeetURL(entry.URI) {
				return entry.URI, nil
			}
		}
		if current.conferenceFailed() {
			return "", errors.New("Google Calendar could not create a Meet conference")
		}
	}
	return "", nil
}

func validMeetURL(value string) bool {
	u, err := url.Parse(value)
	return err == nil && u.Scheme == "https" && u.Host == "meet.google.com" && u.User == nil && len(u.Path) > 1
}

func (c *Calendar) Unschedule(ctx context.Context, id string) error {
	err := c.request(ctx, http.MethodDelete, id, nil, nil)
	if errors.Is(err, calendarStatus(http.StatusNotFound)) || errors.Is(err, calendarStatus(http.StatusGone)) {
		return nil
	}
	return err
}
