package admin

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"embed"
	"encoding/base64"
	"errors"
	"html/template"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"ziqx/whatsapp-assistant/internal/group"
)

const Schema = `
CREATE TABLE IF NOT EXISTS admin_sessions (
    id BLOB PRIMARY KEY,
    expires_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS admin_session_expiry ON admin_sessions (expires_at);
CREATE TABLE IF NOT EXISTS login_limit (
    id INTEGER PRIMARY KEY,
    started_at INTEGER NOT NULL,
    attempts INTEGER NOT NULL
);
INSERT OR IGNORE INTO login_limit (id, started_at, attempts) VALUES (1, 0, 0);
CREATE TABLE IF NOT EXISTS job_runs (
    name TEXT PRIMARY KEY,
    finished_at INTEGER NOT NULL,
    outcome TEXT NOT NULL
);
`

const sessionTTL = 30 * time.Minute

//go:embed login.html dashboard.html admin.css admin.js
var assets embed.FS

var views = template.Must(template.New("").Funcs(template.FuncMap{
	"date": func(unix int64, location *time.Location) string {
		return time.Unix(unix, 0).In(location).Format("Jan 2, 2006 · 15:04 MST")
	},
}).ParseFS(assets, "*.html"))

type WhatsApp interface {
	State() string
	RequestPair() bool
	QR() []byte
}

type Service struct {
	DB           *sql.DB
	Group        *group.Service
	WhatsApp     WhatsApp
	AuthEnabled  bool
	Log          *slog.Logger
	Password     string
	Secure       bool
	Location     *time.Location
	ReminderCron string
	CleanupCron  string
	SendTestPoll func(context.Context) error
}

func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.home)
	mux.HandleFunc("POST /login", s.login)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /admin.css", s.asset("admin.css", "text/css; charset=utf-8"))
	mux.HandleFunc("GET /admin.js", s.asset("admin.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("POST /logout", s.guard(s.logout))
	mux.HandleFunc("POST /settings", s.guard(s.update))
	if s.SendTestPoll != nil {
		mux.HandleFunc("POST /food-polls/test", s.guard(s.testFoodPoll))
	}
	mux.HandleFunc("GET /pair.png", s.guard(s.qr))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; script-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Content-Type-Options", "nosniff")
		mux.ServeHTTP(w, r)
	})
}

func (s *Service) asset(name, mime string) http.HandlerFunc {
	data, _ := assets.ReadFile(name)
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", mime)
		_, _ = w.Write(data)
	}
}

type session struct {
	digest []byte
	csrf   string
	expiry int64
}

func (s *Service) authenticate(r *http.Request) (session, error) {
	cookie, err := r.Cookie(s.cookieName())
	if err != nil {
		return session{}, sql.ErrNoRows
	}
	data, err := base64.RawURLEncoding.Strict().DecodeString(cookie.Value)
	if err != nil || len(data) != 32 {
		return session{}, sql.ErrNoRows
	}
	mac := hmac.New(sha256.New, []byte(s.Password))
	mac.Write(data)
	digest := mac.Sum(nil)
	var expiry int64
	err = s.DB.QueryRowContext(r.Context(), `SELECT expires_at FROM admin_sessions WHERE id=? AND expires_at>?`,
		digest, time.Now().Unix()).Scan(&expiry)
	return session{digest: digest, csrf: csrfToken(digest), expiry: expiry}, err
}

func csrfToken(digest []byte) string {
	mac := hmac.New(sha256.New, digest)
	mac.Write([]byte("admin csrf"))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Service) cookieName() string {
	if s.Secure {
		return "__Host-ziqxy_session"
	}
	return "ziqxy_session"
}

func (s *Service) cookie(value string, maxAge int, expires time.Time) *http.Cookie {
	return &http.Cookie{Name: s.cookieName(), Value: value, Path: "/", HttpOnly: true,
		Secure: s.Secure, SameSite: http.SameSiteStrictMode, MaxAge: maxAge, Expires: expires}
}

func (s *Service) home(w http.ResponseWriter, r *http.Request) {
	sess, err := s.authenticate(r)
	if errors.Is(err, sql.ErrNoRows) {
		s.render(w, http.StatusOK, "login.html", "")
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	s.dashboard(w, r, sess, foodPollTestMessage(r.URL.Query().Get("test-poll")))
}

func (s *Service) guard(next func(http.ResponseWriter, *http.Request, session)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, err := s.authenticate(r)
		if errors.Is(err, sql.ErrNoRows) {
			if r.Method == http.MethodGet {
				http.Error(w, "session expired", http.StatusUnauthorized)
			} else {
				http.Redirect(w, r, "/", http.StatusSeeOther)
			}
			return
		}
		if err != nil {
			s.fail(w, err)
			return
		}
		if r.Method == http.MethodPost {
			r.Body = http.MaxBytesReader(w, r.Body, 4096)
			if err := r.ParseForm(); err != nil || subtle.ConstantTimeCompare([]byte(r.PostForm.Get("csrf")), []byte(sess.csrf)) != 1 {
				http.Error(w, "invalid form", http.StatusForbidden)
				return
			}
		}
		next(w, r, sess)
	}
}

func (s *Service) login(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form", http.StatusBadRequest)
		return
	}
	now := time.Now()
	var attempts int
	err := s.DB.QueryRowContext(r.Context(), `
		UPDATE login_limit
		SET attempts=CASE WHEN started_at<=? THEN 1 ELSE attempts+1 END,
		    started_at=CASE WHEN started_at<=? THEN ? ELSE started_at END
		WHERE id=1 AND (attempts<10 OR started_at<=?) RETURNING attempts`,
		now.Unix()-60, now.Unix()-60, now.Unix(), now.Unix()-60).Scan(&attempts)
	if errors.Is(err, sql.ErrNoRows) {
		w.Header().Set("Retry-After", "60")
		s.render(w, http.StatusTooManyRequests, "login.html", "Too many attempts. Try again in a minute.")
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	input := sha256.Sum256([]byte(r.PostForm.Get("password")))
	expected := sha256.Sum256([]byte(s.Password))
	if subtle.ConstantTimeCompare(input[:], expected[:]) != 1 {
		s.render(w, http.StatusUnauthorized, "login.html", "That password didn't match.")
		return
	}
	raw := make([]byte, 32)
	rand.Read(raw)
	mac := hmac.New(sha256.New, []byte(s.Password))
	mac.Write(raw)
	expires := now.Add(sessionTTL)
	if previous, err := s.authenticate(r); err == nil {
		if _, err := s.DB.ExecContext(r.Context(), `DELETE FROM admin_sessions WHERE id=?`, previous.digest); err != nil {
			s.fail(w, err)
			return
		}
	}
	if _, err := s.DB.ExecContext(r.Context(), `INSERT INTO admin_sessions (id, expires_at) VALUES (?, ?)`, mac.Sum(nil), expires.Unix()); err != nil {
		s.fail(w, err)
		return
	}
	http.SetCookie(w, s.cookie(base64.RawURLEncoding.EncodeToString(raw), int(sessionTTL.Seconds()), expires))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Service) logout(w http.ResponseWriter, r *http.Request, sess session) {
	if _, err := s.DB.ExecContext(r.Context(), `DELETE FROM admin_sessions WHERE id=?`, sess.digest); err != nil {
		s.fail(w, err)
		return
	}
	http.SetCookie(w, s.cookie("", -1, time.Unix(1, 0)))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Service) qr(w http.ResponseWriter, r *http.Request, _ session) {
	if data := s.WhatsApp.QR(); len(data) > 0 {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(data)
		return
	}
	http.NotFound(w, r)
}

func (s *Service) update(w http.ResponseWriter, r *http.Request, sess session) {
	var err error
	switch r.PostForm.Get("action") {
	case "pause", "resume":
		err = s.Group.SetPaused(r.Context(), r.PostForm.Get("action") == "pause")
	case "pair":
		s.WhatsApp.RequestPair()
	case "approve", "revoke":
		err = s.Group.SetApproval(r.Context(), r.PostForm.Get("group"), r.PostForm.Get("action") == "approve")
	default:
		http.Error(w, "invalid action", http.StatusBadRequest)
		return
	}
	if errors.Is(err, group.ErrUnknownGroup) {
		s.dashboard(w, r, sess, err.Error())
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *Service) testFoodPoll(w http.ResponseWriter, r *http.Request, _ session) {
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	result := "sent"
	err := s.SendTestPoll(ctx)
	switch {
	case errors.Is(err, group.ErrFoodPollOffline):
		result = "offline"
	case errors.Is(err, group.ErrFoodPollPaused):
		result = "paused"
	case errors.Is(err, group.ErrFoodPollGroup):
		result = "group"
	case err != nil:
		s.Log.Warn("test food poll was not confirmed", "error", err)
		result = "unconfirmed"
	}
	http.Redirect(w, r, "/?test-poll="+result, http.StatusSeeOther)
}

func foodPollTestMessage(result string) string {
	switch result {
	case "sent":
		return "Test poll sent to ZIQX Crew."
	case "offline":
		return "Connect WhatsApp to send a test poll."
	case "paused":
		return "Resume the assistant to send a test poll."
	case "group":
		return "Check that the ZIQX Crew group is approved and has a unique name among approved groups."
	case "unconfirmed":
		return "WhatsApp didn’t confirm the test poll. Check ZIQX Crew before trying again."
	}
	return ""
}

type job struct {
	Name, Spec, Outcome string
	Last                int64
}

func (s *Service) dashboard(w http.ResponseWriter, r *http.Request, sess session, message string) {
	ctx := r.Context()
	paused, err := s.Group.IsPaused(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}
	channels, err := s.Group.Channels(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}
	tasks, err := s.Group.TaskList(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}
	reminders, err := s.Group.ReminderList(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}
	jobs := []job{{Name: "Reminders", Spec: s.ReminderCron}, {Name: "Cleanup", Spec: s.CleanupCron}}
	for i := range jobs {
		entry := &jobs[i]
		err = s.DB.QueryRowContext(ctx, `SELECT finished_at, outcome FROM job_runs WHERE name=?`, entry.Name).Scan(&entry.Last, &entry.Outcome)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			s.fail(w, err)
			return
		}
	}
	names := make(map[string]string, len(channels))
	for _, channel := range channels {
		if channel.Name != "" {
			names[channel.JID] = channel.Name
		} else {
			names[channel.JID] = channel.JID
		}
	}
	s.render(w, http.StatusOK, "dashboard.html", struct {
		State, CSRF, Message, WakeWord, Expiry string
		Paused, AuthEnabled, TestPollEnabled   bool
		Location                               *time.Location
		Channels                               []group.Channel
		Tasks                                  []group.Task
		Reminders                              []group.Reminder
		Jobs                                   []job
		Names                                  map[string]string
	}{
		s.WhatsApp.State(), sess.csrf, message, s.Group.WakeWord, strconv.FormatInt(sess.expiry, 10),
		paused, s.AuthEnabled, s.SendTestPoll != nil, s.Location, channels, tasks, reminders, jobs, names,
	})
}

func (s *Service) render(w http.ResponseWriter, status int, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := views.ExecuteTemplate(w, name, data); err != nil {
		s.Log.Error("admin page render failed", "error", err)
	}
}

func (s *Service) fail(w http.ResponseWriter, err error) {
	s.Log.Error("admin operation failed", "error", err)
	http.Error(w, "Service temporarily unavailable.", http.StatusServiceUnavailable)
}

func (s *Service) RecordJob(ctx context.Context, name, outcome string) {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO job_runs(name, finished_at, outcome) VALUES (?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET finished_at=excluded.finished_at, outcome=excluded.outcome`, name, time.Now().Unix(), strings.TrimSpace(outcome))
	if err != nil && ctx.Err() == nil {
		s.Log.Error("could not save cron result", "job", name, "error", err)
	}
}

func (s *Service) Cleanup(ctx context.Context) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM admin_sessions WHERE expires_at<=?`, time.Now().Unix())
	return err
}
