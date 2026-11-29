package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"
)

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

func (c *Callback) Send(ctx context.Context, code, phone string) error {
	body, err := json.Marshal(struct {
		AuthCode string `json:"authCode"`
		Phone    string `json:"phone"`
	}{AuthCode: code, Phone: phone})
	if err != nil {
		return errors.New("could not encode auth callback")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return errors.New("could not construct auth callback request")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	response, err := c.client.Do(req)
	if err != nil {
		return errors.New("could not reach auth callback endpoint")
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("auth callback returned HTTP %d", response.StatusCode)
	}
	return nil
}
