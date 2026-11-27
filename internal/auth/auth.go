package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const TTL = 5 * time.Minute

const Schema = `
CREATE TABLE IF NOT EXISTS verifications (
    id TEXT PRIMARY KEY,
    code_hash BLOB NOT NULL UNIQUE,
    keyword TEXT NOT NULL COLLATE NOCASE,
    phone TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    verified_at INTEGER,
    consumed_at INTEGER
);
CREATE INDEX IF NOT EXISTS verifications_phone ON verifications (phone, expires_at);
CREATE INDEX IF NOT EXISTS verifications_expiry ON verifications (expires_at);
CREATE TABLE IF NOT EXISTS auth_settings (name TEXT PRIMARY KEY, value TEXT NOT NULL);
INSERT OR IGNORE INTO auth_settings (name,value) VALUES ('keyword','ZAUTH');
`

var (
	phonePattern   = regexp.MustCompile(`^[1-9][0-9]{6,14}$`)
	keywordPattern = regexp.MustCompile(`^[A-Z][A-Z0-9_-]{1,23}$`)
	ErrKeyword     = errors.New("Use 2–24 letters, digits, hyphens or underscores, starting with a letter.")
)

func ValidPhone(digits string) bool { return phonePattern.MatchString(digits) }

type Service struct {
	DB           *sql.DB
	Log          *slog.Logger
	APIToken     string
	Phone        string
	PhoneID      string
	BusinessID   string
	AppSecret    string
	WebhookToken string
}

func (s *Service) RegisterAPI(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/verifications", s.authorize(s.create))
	mux.HandleFunc("GET /v1/verifications/{id}", s.authorize(s.status))
	mux.HandleFunc("POST /v1/verifications/{id}/consume", s.authorize(s.consume))
}

func (s *Service) RegisterWebhook(mux *http.ServeMux) {
	mux.HandleFunc("GET /webhooks/whatsapp", s.verifyWebhook)
	mux.HandleFunc("POST /webhooks/whatsapp", s.receiveWebhook)
}

func (s *Service) authorize(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || !secretEqual(token, s.APIToken) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			reply(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		next(w, r)
	}
}

func secretEqual(a, b string) bool {
	left, right := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(left[:], right[:]) == 1
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (s *Service) fail(w http.ResponseWriter, err error) {
	s.Log.Error("verification database operation failed", "error", err)
	reply(w, http.StatusServiceUnavailable, map[string]string{"error": "temporarily_unavailable"})
}

func (s *Service) create(w http.ResponseWriter, r *http.Request) {
	var input struct {
		Phone string `json:"phone"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	decoder.DisallowUnknownFields()
	err := decoder.Decode(&input)
	phone, hasPlus := strings.CutPrefix(input.Phone, "+")
	if err != nil || decoder.Decode(new(any)) != io.EOF || !hasPlus || !ValidPhone(phone) {
		reply(w, http.StatusBadRequest, map[string]string{"error": "expected_e164_phone"})
		return
	}

	id := randomToken()
	code := randomToken()
	digest := sha256.Sum256([]byte(code))
	now := time.Now().UTC()
	expires := now.Add(TTL)
	var keyword string
	err = s.DB.QueryRowContext(r.Context(), `
		INSERT INTO verifications (id, code_hash, phone, created_at, expires_at, keyword)
		SELECT ?, ?, ?, ?, ?, (SELECT value FROM auth_settings WHERE name='keyword')
		WHERE (SELECT COUNT(*) FROM verifications WHERE phone=? AND expires_at>?) < 5
		RETURNING keyword`, id, digest[:], phone, now.Unix(), expires.Unix(), phone, now.Unix()).Scan(&keyword)
	if errors.Is(err, sql.ErrNoRows) {
		w.Header().Set("Retry-After", "60")
		reply(w, http.StatusTooManyRequests, map[string]string{"error": "too_many_challenges"})
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	link := url.URL{Scheme: "https", Host: "wa.me", Path: "/" + s.Phone}
	link.RawQuery = url.Values{"text": {keyword + " " + code}}.Encode()
	reply(w, http.StatusCreated, struct {
		ID          string    `json:"id"`
		WhatsAppURL string    `json:"whatsapp_url"`
		ExpiresAt   time.Time `json:"expires_at"`
	}{id, link.String(), time.Unix(expires.Unix(), 0).UTC()})
}

func randomToken() string {
	var token [24]byte
	rand.Read(token[:])
	return base64.RawURLEncoding.EncodeToString(token[:])
}

func (s *Service) status(w http.ResponseWriter, r *http.Request) {
	s.writeStatus(w, r, false)
}

func (s *Service) writeStatus(w http.ResponseWriter, r *http.Request, consuming bool) {
	var expires int64
	var verified, consumed sql.NullInt64
	err := s.DB.QueryRowContext(r.Context(), `SELECT expires_at, verified_at, consumed_at FROM verifications WHERE id=?`,
		r.PathValue("id")).Scan(&expires, &verified, &consumed)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		reply(w, http.StatusNotFound, map[string]string{"error": "unknown_challenge"})
	case err != nil:
		s.fail(w, err)
	case expires <= time.Now().Unix():
		reply(w, http.StatusGone, map[string]string{"status": "expired"})
	default:
		state := "pending"
		if consumed.Valid {
			state = "consumed"
		} else if verified.Valid {
			state = "verified"
		}
		code := http.StatusOK
		if consuming {
			code = http.StatusConflict
		}
		reply(w, code, map[string]string{"status": state})
	}
}

func (s *Service) consume(w http.ResponseWriter, r *http.Request) {
	now := time.Now().Unix()
	var phone string
	var verifiedAt int64
	err := s.DB.QueryRowContext(r.Context(), `
		UPDATE verifications SET consumed_at=?
		WHERE id=? AND expires_at>? AND verified_at IS NOT NULL AND consumed_at IS NULL
		RETURNING phone, verified_at`, now, r.PathValue("id"), now).Scan(&phone, &verifiedAt)
	if errors.Is(err, sql.ErrNoRows) {
		s.writeStatus(w, r, true)
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	reply(w, http.StatusOK, struct {
		Phone      string    `json:"phone"`
		VerifiedAt time.Time `json:"verified_at"`
	}{"+" + phone, time.Unix(verifiedAt, 0).UTC()})
}

func (s *Service) Keyword(ctx context.Context) (string, error) {
	var keyword string
	err := s.DB.QueryRowContext(ctx, `SELECT value FROM auth_settings WHERE name='keyword'`).Scan(&keyword)
	return keyword, err
}

func (s *Service) SetKeyword(ctx context.Context, keyword string) error {
	keyword = strings.ToUpper(strings.TrimSpace(keyword))
	if !keywordPattern.MatchString(keyword) {
		return ErrKeyword
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE auth_settings SET value=? WHERE name='keyword'`, keyword)
	return err
}

func (s *Service) Cleanup(ctx context.Context) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM verifications WHERE expires_at<=?`, time.Now().Unix())
	return err
}
