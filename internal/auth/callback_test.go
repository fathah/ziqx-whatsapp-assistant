package auth

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

type callbackRoundTripper func(*http.Request) (*http.Response, error)

func (f callbackRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCallbackRetriesTimeoutWithSameRequest(t *testing.T) {
	callback := NewCallback("https://example.com/callback", "test-token")
	var attempts int
	callback.client.Transport = callbackRoundTripper(func(r *http.Request) (*http.Response, error) {
		attempts++
		defer r.Body.Close()
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != `{"authCode":"ZAUTHAB12CD34EF56","phone":"+12025550123"}` {
			t.Errorf("unexpected request on attempt %d: %q, %v", attempts, body, err)
		}
		if attempts == 1 {
			return nil, context.DeadlineExceeded
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"success":true,"message":"Already confirmed."}`))}, nil
	})
	got, err := callback.Send(t.Context(), "ZAUTHAB12CD34EF56", "+12025550123")
	if err != nil || attempts != 2 || !got.Success || got.Message != "Already confirmed." {
		t.Fatalf("result = %+v, attempts = %d, error = %v", got, attempts, err)
	}
}
