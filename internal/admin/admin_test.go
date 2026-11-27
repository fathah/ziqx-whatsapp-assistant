package admin

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"ziqx/whatsapp-assistant/internal/group"
	"ziqx/whatsapp-assistant/internal/sqlite"
)

type offlineWhatsApp struct{}

func (offlineWhatsApp) State() string     { return "Unpaired" }
func (offlineWhatsApp) RequestPair() bool { return true }
func (offlineWhatsApp) QR() []byte        { return nil }

func TestAdminPasswordSessionAndSettings(t *testing.T) {
	dir := t.TempDir()
	adminDB, err := sqlite.Open(t.Context(), filepath.Join(dir, "admin.db"), Schema)
	if err != nil {
		t.Fatal(err)
	}
	defer adminDB.Close()
	groupDB, err := sqlite.Open(t.Context(), filepath.Join(dir, "assistant.db"), group.Schema)
	if err != nil {
		t.Fatal(err)
	}
	defer groupDB.Close()
	testPolls := 0
	s := &Service{DB: adminDB, Group: &group.Service{DB: groupDB, WakeWord: "@ziqxy"},
		Location: time.UTC, WhatsApp: offlineWhatsApp{}, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Password: "admin-pass-for-tests", Secure: true,
		SendTestPoll: func(context.Context) error { testPolls++; return nil }}
	handler := s.Handler()
	request := func(method, target string, values url.Values, cookie *http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, target, strings.NewReader(values.Encode()))
		if method == http.MethodPost {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if cookie != nil {
			r.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w
	}
	if body := request("GET", "/", nil, nil).Body.String(); !strings.Contains(body, "Admin password") || strings.Contains(body, "Group approvals") {
		t.Fatal("dashboard exposed before login")
	}
	if bad := request("POST", "/login", url.Values{"password": {"wrong"}}, nil); bad.Code != http.StatusUnauthorized {
		t.Fatalf("invalid password returned %d", bad.Code)
	}
	now := time.Now()
	login := request("POST", "/login", url.Values{"password": {s.Password}}, nil)
	cookies := login.Result().Cookies()
	if login.Code != http.StatusSeeOther || len(cookies) != 1 {
		t.Fatalf("login failed: %d %d", login.Code, len(cookies))
	}
	cookie := cookies[0]
	if cookie.MaxAge != 1800 || !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteStrictMode ||
		cookie.Expires.Before(now.Add(1798*time.Second)) || cookie.Expires.After(now.Add(1801*time.Second)) {
		t.Fatalf("invalid session lifetime or attributes: %+v", cookie)
	}
	page := request("GET", "/", nil, cookie)
	re := regexp.MustCompile(`name="csrf" value="([^"]+)"`)
	match := re.FindStringSubmatch(page.Body.String())
	if page.Code != http.StatusOK || len(match) != 2 || !strings.Contains(page.Body.String(), "Group approvals") {
		t.Fatalf("dashboard did not render: %d %s", page.Code, page.Body)
	}
	if strings.Contains(page.Body.String(), `name="keyword"`) {
		t.Fatal("dashboard still shows the auth keyword editor")
	}
	if strings.Contains(page.Body.String(), "Login verification") {
		t.Fatal("dashboard shows login verification while it is disabled")
	}
	if !strings.Contains(page.Body.String(), "Send test poll") {
		t.Fatal("dashboard does not show the test poll control")
	}
	if res := request("POST", "/food-polls/test", url.Values{"csrf": {match[1]}}, nil); res.Code != http.StatusSeeOther || testPolls != 0 {
		t.Fatalf("unauthenticated request triggered a test poll: status %d, sends %d", res.Code, testPolls)
	}
	if res := request("POST", "/food-polls/test", nil, cookie); res.Code != http.StatusForbidden || testPolls != 0 {
		t.Fatalf("request without CSRF triggered a test poll: status %d, sends %d", res.Code, testPolls)
	}
	res := request("POST", "/food-polls/test", url.Values{"csrf": {match[1]}}, cookie)
	if res.Code != http.StatusSeeOther || testPolls != 1 || res.Header().Get("Location") != "/?test-poll=sent" {
		t.Fatalf("test poll request returned %d, location %q, sends %d", res.Code, res.Header().Get("Location"), testPolls)
	}
	if result := request("GET", res.Header().Get("Location"), nil, cookie); !strings.Contains(result.Body.String(), "Test poll sent to ZIQX Crew.") || testPolls != 1 {
		t.Fatalf("result page did not confirm the test poll or sent another poll: status %d, sends %d", result.Code, testPolls)
	}
	form := url.Values{"action": {"pause"}}
	if bad := request("POST", "/settings", form, cookie); bad.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF returned %d", bad.Code)
	}
	form.Set("csrf", match[1])
	if ok := request("POST", "/settings", form, cookie); ok.Code != http.StatusSeeOther {
		t.Fatalf("pause returned %d", ok.Code)
	}
	if paused, err := s.Group.IsPaused(t.Context()); err != nil || !paused {
		t.Fatalf("pause did not take effect: %v %v", paused, err)
	}
	form.Set("action", "keyword")
	form.Set("keyword", "ZLOGIN")
	if old := request("POST", "/settings", form, cookie); old.Code != http.StatusBadRequest {
		t.Fatalf("old keyword endpoint returned %d", old.Code)
	}
	if _, err := adminDB.ExecContext(t.Context(), `UPDATE admin_sessions SET expires_at=0`); err != nil {
		t.Fatal(err)
	}
	if body := request("GET", "/", nil, cookie).Body.String(); !strings.Contains(body, "Admin password") {
		t.Fatal("expired session could still open dashboard")
	}
}
