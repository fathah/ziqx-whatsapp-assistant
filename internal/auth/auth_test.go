package auth

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"ziqx/whatsapp-assistant/internal/sqlite"
)

func TestVerificationAcceptsOnlyMatchingSignedWebhookAndConsumesOnce(t *testing.T) {
	db, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "auth.db"), Schema)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := &Service{DB: db, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), APIToken: "test-api-secret",
		Phone: "919000000001", PhoneID: "123", BusinessID: "456", AppSecret: "test-app-secret", WebhookToken: "test-webhook-token", Keyword: "ZAUTH"}
	api, hook := http.NewServeMux(), http.NewServeMux()
	s.RegisterAPI(api)
	s.RegisterWebhook(hook)

	probe := httptest.NewRecorder()
	hook.ServeHTTP(probe, httptest.NewRequest("GET", "/webhooks/whatsapp?hub.mode=subscribe&hub.verify_token=test-webhook-token&hub.challenge=321", nil))
	if probe.Code != http.StatusOK || probe.Body.String() != "321" {
		t.Fatalf("subscription response %d %q", probe.Code, probe.Body.String())
	}
	unauthorized := httptest.NewRecorder()
	api.ServeHTTP(unauthorized, httptest.NewRequest("POST", "/v1/verifications", nil))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated API returned %d", unauthorized.Code)
	}
	created := authRequest(api, s.APIToken, "POST", "/v1/verifications", `{"phone":"+919000000002"}`)
	if created.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", created.Code, created.Body)
	}
	var challenge struct {
		ID  string `json:"id"`
		URL string `json:"whatsapp_url"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &challenge); err != nil {
		t.Fatal(err)
	}
	link, err := url.Parse(challenge.URL)
	if err != nil || link.Host != "wa.me" || link.Path != "/"+s.Phone {
		t.Fatalf("unexpected link: %q", challenge.URL)
	}
	prefix, code, ok := strings.Cut(link.Query().Get("text"), " ")
	if !ok || prefix != "ZAUTH" || len(code) != 32 {
		t.Fatalf("unexpected challenge text %q", link.Query().Get("text"))
	}
	updated := *s
	updated.Keyword = "ZLOGIN"
	api, hook = http.NewServeMux(), http.NewServeMux()
	updated.RegisterAPI(api)
	updated.RegisterWebhook(hook)
	newChallenge := authRequest(api, updated.APIToken, "POST", "/v1/verifications", `{"phone":"+919000000002"}`)
	if newChallenge.Code != http.StatusCreated || !strings.Contains(newChallenge.Body.String(), "text=ZLOGIN+") {
		t.Fatalf("new challenges did not use the configured keyword: %d %s", newChallenge.Code, newChallenge.Body)
	}
	path := "/v1/verifications/" + challenge.ID
	if got := authRequest(api, s.APIToken, "POST", path+"/consume", ""); got.Code != http.StatusConflict {
		t.Fatalf("consume while pending: %d", got.Code)
	}
	checks := []struct {
		phone, phoneID, keyword, key string
		status                       int
	}{
		{"919000000002", "123", "ZAUTH", "invalid", http.StatusUnauthorized},
		{"919000000003", "123", "ZAUTH", s.AppSecret, http.StatusOK},
		{"919000000002", "999", "ZAUTH", s.AppSecret, http.StatusOK},
		{"919000000002", "123", "ZLOGIN", s.AppSecret, http.StatusOK},
	}
	for _, tt := range checks {
		if got := messageHook(t, hook, tt.key, s.BusinessID, tt.phoneID, tt.phone, tt.keyword+" "+code); got != tt.status {
			t.Fatalf("webhook returned %d, want %d", got, tt.status)
		}
	}
	got := authRequest(api, s.APIToken, "GET", path, "")
	if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "pending") {
		t.Fatalf("unexpected status: %d %s", got.Code, got.Body)
	}
	if status := messageHook(t, hook, s.AppSecret, s.BusinessID, s.PhoneID, "919000000002", "zauth "+code); status != http.StatusOK {
		t.Fatalf("valid webhook returned %d", status)
	}
	codes := make(chan int, 2)
	var requests sync.WaitGroup
	for range 2 {
		requests.Go(func() {
			response := authRequest(api, s.APIToken, "POST", path+"/consume", "")
			codes <- response.Code
			if response.Code == http.StatusOK && !strings.Contains(response.Body.String(), "+919000000002") {
				t.Errorf("wrong verified number: %s", response.Body)
			}
		})
	}
	requests.Wait()
	one, two := <-codes, <-codes
	if min(one, two) != http.StatusOK || max(one, two) != http.StatusConflict {
		t.Fatalf("concurrent proof consumption: %d %d", one, two)
	}
	if status := messageHook(t, hook, s.AppSecret, s.BusinessID, s.PhoneID, "919000000002", "ZAUTH "+code); status != http.StatusOK {
		t.Fatalf("replayed webhook returned %d", status)
	}
	if got := authRequest(api, s.APIToken, "POST", path+"/consume", ""); got.Code != http.StatusConflict {
		t.Fatalf("replayed message reactivated proof: %d", got.Code)
	}
}

func authRequest(handler http.Handler, key, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func messageHook(t *testing.T, handler http.Handler, key, business, phoneID, sender, text string) int {
	t.Helper()
	var info notification
	payload := fmt.Sprintf(`{"object":"whatsapp_business_account","entry":[{"id":%q,"changes":[{"field":"messages","value":{"messaging_product":"whatsapp","metadata":{"phone_number_id":%q},"messages":[{"from":%q,"type":"text","timestamp":%q,"text":{"body":%q}}]}}]}]}`,
		business, phoneID, sender, strconv.FormatInt(time.Now().Unix(), 10), text)
	if err := json.Unmarshal([]byte(payload), &info); err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(payload))
	req := httptest.NewRequest("POST", "/webhooks/whatsapp", bytes.NewBufferString(payload))
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec.Code
}
