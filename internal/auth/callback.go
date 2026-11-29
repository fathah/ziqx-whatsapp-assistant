package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

var errCallbackTimeout = errors.New("auth callback timed out")

type CallbackResponse struct {
	Success bool
	Message string
}

type Callback struct {
	endpoint, token string
	client          http.Client
}

func NewCallback(endpoint, token string) *Callback {
	return &Callback{endpoint: endpoint, token: token, client: http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
}

func (c *Callback) Send(ctx context.Context, code, phone string) (CallbackResponse, error) {
	body, err := json.Marshal(struct {
		AuthCode string `json:"authCode"`
		Phone    string `json:"phone"`
	}{AuthCode: code, Phone: phone})
	if err != nil {
		return CallbackResponse{}, errors.New("could not encode auth callback")
	}
	response, err := c.post(ctx, body)
	if errors.Is(err, errCallbackTimeout) && ctx.Err() == nil {
		return c.post(ctx, body)
	}
	return response, err
}

func (c *Callback) post(ctx context.Context, body []byte) (CallbackResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return CallbackResponse{}, errors.New("could not construct auth callback request")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	response, err := c.client.Do(req)
	if err != nil {
		if os.IsTimeout(err) {
			return CallbackResponse{}, errCallbackTimeout
		}
		return CallbackResponse{}, errors.New("could not reach auth callback endpoint")
	}
	defer response.Body.Close()
	const maxResponseSize = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxResponseSize+1))
	if os.IsTimeout(err) {
		return CallbackResponse{}, errCallbackTimeout
	}
	var result struct {
		Success *bool  `json:"success"`
		Message string `json:"message"`
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err != nil || len(raw) > maxResponseSize || decoder.Decode(&result) != nil ||
		decoder.Decode(new(any)) != io.EOF || result.Success == nil || strings.TrimSpace(result.Message) == "" {
		return CallbackResponse{}, fmt.Errorf("auth callback returned an invalid response (HTTP %d)", response.StatusCode)
	}
	return CallbackResponse{Success: *result.Success, Message: result.Message}, nil
}
