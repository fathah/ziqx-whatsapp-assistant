package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type notification struct {
	Object string `json:"object"`
	Entry  []struct {
		ID      string `json:"id"`
		Changes []struct {
			Field string `json:"field"`
			Value struct {
				Product  string `json:"messaging_product"`
				Metadata struct {
					PhoneID string `json:"phone_number_id"`
				} `json:"metadata"`
				Messages []incomingMessage `json:"messages"`
			} `json:"value"`
		} `json:"changes"`
	} `json:"entry"`
}

type incomingMessage struct {
	From      string `json:"from"`
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	Text      struct {
		Body string `json:"body"`
	} `json:"text"`
}

func (s *Service) verifyWebhook(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	if query.Get("hub.mode") != "subscribe" || !secretEqual(query.Get("hub.verify_token"), s.WebhookToken) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.WriteString(w, query.Get("hub.challenge"))
}

func (s *Service) receiveWebhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	signed, prefixed := strings.CutPrefix(r.Header.Get("X-Hub-Signature-256"), "sha256=")
	signature, err := hex.DecodeString(signed)
	mac := hmac.New(sha256.New, []byte(s.AppSecret))
	mac.Write(body)
	if !prefixed || err != nil || !hmac.Equal(signature, mac.Sum(nil)) {
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	var payload notification
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(w, "invalid notification", http.StatusBadRequest)
		return
	}
	if payload.Object == "whatsapp_business_account" {
		for _, entry := range payload.Entry {
			if entry.ID != s.BusinessID {
				continue
			}
			for _, change := range entry.Changes {
				if change.Field != "messages" || change.Value.Product != "whatsapp" || change.Value.Metadata.PhoneID != s.PhoneID {
					continue
				}
				for _, message := range change.Value.Messages {
					if err := s.accept(r, message); err != nil {
						s.Log.Error("verification webhook write failed", "error", err)
						http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
						return
					}
				}
			}
		}
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Service) accept(r *http.Request, message incomingMessage) error {
	if message.Type != "text" || !ValidPhone(message.From) {
		return nil
	}
	text := strings.Fields(message.Text.Body)
	if len(text) != 2 || !keywordPattern.MatchString(strings.ToUpper(text[0])) || len(text[1]) != 32 {
		return nil
	}
	if decoded, err := base64.RawURLEncoding.Strict().DecodeString(text[1]); err != nil || len(decoded) != 24 {
		return nil
	}
	now := time.Now().Unix()
	sent, err := strconv.ParseInt(message.Timestamp, 10, 64)
	if err != nil || sent <= 0 || sent > now+30 {
		return nil
	}
	digest := sha256.Sum256([]byte(text[1]))
	_, err = s.DB.ExecContext(r.Context(), `
		UPDATE verifications SET verified_at=?
		WHERE code_hash=? AND phone=? AND keyword=? AND verified_at IS NULL AND consumed_at IS NULL
		  AND created_at<=? AND expires_at>? AND expires_at>?`, now, digest[:], message.From, text[0], sent, now, sent)
	return err
}
