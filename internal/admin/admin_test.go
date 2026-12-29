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
	groupDB, err := group.OpenDatabase(t.Context(), filepath.Join(dir, "assistant.db"))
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
	if strings.Contains(page.Body.String(), "Open tasks") || strings.Contains(page.Body.String(), "Task and standalone reminders") {
		t.Fatal("home still includes the task or reminder lists")
	}
	for path, title := range map[string]string{"/tasks": "Tasks", "/reminders": "Reminders", "/people": "People", "/clients": "Clients",
		"/memory": "Memory", "/knowledge": "Knowledge base", "/prompts": "AI prompts"} {
		view := request("GET", path, nil, cookie)
		if view.Code != http.StatusOK || !strings.Contains(view.Body.String(), "<h1>"+title+"</h1>") ||
			!strings.Contains(view.Body.String(), `href="`+path+`" aria-current="page"`) {
			t.Fatalf("management page %s: %d %s", path, view.Code, view.Body)
		}
	}
	const person = "222@lid"
	if err := s.Group.Enqueue(t.Context(), group.Message{Channel: person, Sender: person, ID: "private",
		Body: "remember original", Original: "remember original", Time: time.Now(), Personal: true}); err != nil {
		t.Fatal(err)
	}
	if body := request("GET", "/people", nil, cookie).Body.String(); !strings.Contains(body, `value="user" selected>Normal user</option>`) {
		t.Fatalf("new contact did not default to Normal user: %s", body)
	}
	changes := []struct{ path, key, value, check string }{
		{"/people", "role", "admin", `value="admin" selected>Admin</option>`},
		{"/people", "name", "Boss", `value="Boss"`},
		{"/memory?edit=1", "text", "corrected memory", "corrected memory"},
		{"/knowledge?scope=contact%3A222%40lid", "notes", "contact reference", "contact reference"},
		{"/prompts?prompt=text.group_answer", "instructions", "Respond in one sentence.", "Respond in one sentence."},
	}
	for _, change := range changes {
		fields := url.Values{change.key: {change.value}, "person": {person}}
		if response := request("POST", change.path, fields, cookie); response.Code != http.StatusForbidden {
			t.Fatalf("update without CSRF on %s: %d", change.path, response.Code)
		}
		fields.Set("csrf", match[1])
		response := request("POST", change.path, fields, cookie)
		if response.Code != http.StatusSeeOther {
			t.Fatalf("save %s: %d %s", change.path, response.Code, response.Body)
		}
		result := request("GET", response.Header().Get("Location"), nil, cookie)
		if result.Code != http.StatusOK || !strings.Contains(result.Body.String(), change.check) {
			t.Fatalf("updated %s: %d %s", change.path, result.Code, result.Body)
		}
	}
	personForm := url.Values{"csrf": {match[1]}, "person": {person}, "name": {"New name"}, "role": {"owner"}}
	if res := request("POST", "/people", personForm, cookie); res.Code != http.StatusBadRequest ||
		!strings.Contains(res.Body.String(), group.ErrInvalidRole.Error()) || !strings.Contains(res.Body.String(), `value="Boss"`) ||
		!strings.Contains(res.Body.String(), `value="admin" selected`) {
		t.Fatalf("invalid role should leave both fields unchanged: %d %s", res.Code, res.Body)
	}
	personForm.Set("role", "user")
	if res := request("POST", "/people", personForm, cookie); res.Code != http.StatusSeeOther {
		t.Fatalf("save name and role: %d %s", res.Code, res.Body)
	}
	if people, err := s.Group.People(t.Context()); err != nil || len(people) != 1 || people[0].Name != "New name" || people[0].Role != "user" {
		t.Fatalf("saved name and role: %+v (%v)", people, err)
	}
	personForm.Set("original_role", "admin")
	personForm.Set("role", "admin")
	personForm.Set("name", "Renamed")
	if res := request("POST", "/people", personForm, cookie); res.Code != http.StatusSeeOther {
		t.Fatalf("save name from an older page: %d %s", res.Code, res.Body)
	}
	if people, err := s.Group.People(t.Context()); err != nil || len(people) != 1 || people[0].Name != "Renamed" || people[0].Role != "user" {
		t.Fatalf("name edit restored a revoked role: %+v (%v)", people, err)
	}
	t.Run("client management", func(t *testing.T) {
		if res := request("GET", "/clients", nil, nil); res.Code != http.StatusUnauthorized {
			t.Fatalf("clients visible before login: %d", res.Code)
		}
		if res := request("GET", "/clients?new=1", nil, cookie); !strings.Contains(res.Body.String(), `name="whatsapp"`) {
			t.Fatalf("missing add form: %s", res.Body)
		}
		fields := url.Values{"name": {"Asha"}, "company": {"ABC LLP"}, "whatsapp": {"987654321"}, "website": {"example.com"}, "project": {"Store"}}
		if res := request("POST", "/clients", fields, cookie); res.Code != http.StatusForbidden {
			t.Fatalf("client save without CSRF: %d", res.Code)
		}
		fields.Set("csrf", match[1])
		if res := request("POST", "/clients", fields, cookie); res.Code != http.StatusSeeOther {
			t.Fatalf("client save failed: %d %s", res.Code, res.Body)
		}
		body := request("GET", "/clients", nil, cookie).Body.String()
		for _, want := range []string{"Asha", "ABC LLP", "91987654321", "Check number", "example.com", "Store", `href="/clients?edit=1"`} {
			if !strings.Contains(body, want) {
				t.Errorf("missing %q in clients table: %s", want, body)
			}
		}
		const edit = "/clients?edit=1"
		if res := request("GET", edit, nil, cookie); !strings.Contains(res.Body.String(), `value="Asha"`) || !strings.Contains(res.Body.String(), `action="/clients?edit=1"`) {
			t.Fatalf("missing client editor: %s", res.Body)
		}
		fields.Set("whatsapp", "invalid")
		if res := request("POST", edit, fields, cookie); res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), `value="invalid"`) {
			t.Fatalf("invalid form lost input: %d %s", res.Code, res.Body)
		}
		fields.Set("whatsapp", "9876543210")
		if res := request("POST", edit, fields, cookie); res.Code != http.StatusSeeOther {
			t.Fatalf("edit client: %d %s", res.Code, res.Body)
		}
		if clients, err := s.Group.Clients(t.Context()); err != nil || len(clients) != 1 || clients[0].WhatsApp != "+919876543210" {
			t.Fatalf("client after edit: %+v (%v)", clients, err)
		}
		const view = "/clients?view=1"
		if res := request("GET", view, nil, nil); res.Code != http.StatusUnauthorized {
			t.Fatalf("public history: %d", res.Code)
		}
		if res := request("GET", view, nil, cookie); !strings.Contains(res.Body.String(), "No messages recorded") {
			t.Fatalf("missing empty history: %s", res.Body)
		}
		if res := request("GET", "/clients?view=99", nil, cookie); res.Code != http.StatusBadRequest {
			t.Fatalf("invalid client: %d", res.Code)
		}
		const jid = "919876543210@s.whatsapp.net"
		m := group.Message{ID: "incoming", Personal: true, Channel: jid, Sender: jid, Time: time.Now(), Original: "Checking <script>now</script>", RequireBotReply: true}
		if err := s.Group.Enqueue(t.Context(), m); err != nil {
			t.Fatal(err)
		}
		m.FromMe, m.ID, m.Original = true, "outgoing", "Thank you!"
		if err := s.Group.Enqueue(t.Context(), m); err != nil {
			t.Fatal(err)
		}
		body = request("GET", "/clients", nil, cookie).Body.String()
		if !strings.Contains(body, `href="/clients?view=1"`) || !strings.Contains(body, "1 to review") {
			t.Fatalf("conversation missing: %s", body)
		}
		body = request("GET", view, nil, cookie).Body.String()
		for _, want := range []string{"Checking &lt;script&gt;now&lt;/script&gt;", "Thank you!", "Needs manual handling", "Mark handled", "Received", "Sent"} {
			if !strings.Contains(body, want) {
				t.Fatalf("missing %q: %s", want, body)
			}
		}
		if body = request("GET", view+"&manual=1", nil, cookie).Body.String(); strings.Contains(body, "Thank you!") || !strings.Contains(body, "Mark handled") {
			t.Fatalf("filtered history: %s", body)
		}
		review := url.Values{"entry": {"1"}, "action": {"handled"}}
		if res := request("POST", view, review, cookie); res.Code != http.StatusForbidden {
			t.Fatalf("missing CSRF: %d", res.Code)
		}
		review.Set("csrf", match[1])
		if res := request("POST", view, review, cookie); res.Code != http.StatusSeeOther || !strings.Contains(res.Header().Get("Location"), "view=1") {
			t.Fatalf("review: %d %s", res.Code, res.Body)
		}
		if body = request("GET", view, nil, cookie).Body.String(); !strings.Contains(body, "Reopen") || strings.Contains(body, "Mark handled") {
			t.Fatalf("handled: %s", body)
		}
		review.Set("action", "reopen")
		if res := request("POST", view, review, cookie); res.Code != http.StatusSeeOther {
			t.Fatalf("reopen: %d %s", res.Code, res.Body)
		}
	})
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
