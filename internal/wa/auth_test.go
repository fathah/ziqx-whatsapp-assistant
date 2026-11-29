package wa

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"

	"ziqx/whatsapp-assistant/internal/auth"
)

type recordedAuthReplies map[string]string

func (r recordedAuthReplies) HasAuthReply(_ context.Context, id string) (bool, error) {
	_, exists := r[id]
	return exists, nil
}

func (r recordedAuthReplies) QueueAuthReply(_ context.Context, id, channel, text string, _ time.Time) error {
	r[id] = channel + " " + text
	return nil
}

func TestForwardAuthCode(t *testing.T) {
	const code = "ZAUTHAB12CD34EF56"
	const reply = "Get a new sign-in code in Ziqx."
	phone := types.NewJID("12025550123", types.DefaultUserServer)
	lid := types.NewJID("123456789012", types.HiddenUserServer)
	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		if r.Method != http.MethodPost || r.URL.Path != "/auth/whatsapp" ||
			r.Header.Get("Authorization") != "Bearer test-bot-token" || r.Header.Get("Content-Type") != "application/json" {
			t.Error("unexpected auth callback request")
		}
		var payload map[string]string
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || len(payload) != 2 ||
			payload["authCode"] != code || payload["phone"] != "+12025550123" {
			t.Errorf("unexpected auth callback payload: %v, %v", payload, err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusGone)
		if err := json.NewEncoder(w).Encode(map[string]any{"success": false, "message": reply}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	callback := auth.NewCallback(server.URL+"/auth/whatsapp", "test-bot-token")

	for _, tt := range []struct {
		name, text                 string
		sender, alt, mapped        types.JID
		extended, group, own, edit bool
		matched, posted, expired   bool
	}{
		{name: "phone sender", text: code, sender: phone, matched: true, posted: true},
		{name: "alternate phone", text: code, sender: lid, alt: phone, extended: true, matched: true, posted: true},
		{name: "mapped phone", text: code, sender: lid, mapped: phone, matched: true, posted: true},
		{name: "LID without phone", text: code, sender: lid, matched: true},
		{name: "short", text: code[:16], sender: phone},
		{name: "long", text: code + "A", sender: phone},
		{name: "lowercase prefix", text: "zauth" + code[5:], sender: phone},
		{name: "leading whitespace", text: " " + code[0:16], sender: phone},
		{name: "group", text: code, sender: phone, group: true},
		{name: "own message", text: code, sender: phone, own: true},
		{name: "edited message", text: code, sender: phone, edit: true},
		{name: "expired reply window", text: code, sender: phone, matched: true, expired: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			chat := tt.sender
			if tt.group {
				chat = types.NewJID("123", types.GroupServer)
			}
			message := &waE2E.Message{Conversation: proto.String(tt.text)}
			if tt.extended {
				message = &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String(tt.text)}}
			}
			timestamp := time.Now()
			if tt.expired {
				timestamp = timestamp.Add(-25 * time.Hour)
			}
			event := &events.Message{
				Info: types.MessageInfo{MessageSource: types.MessageSource{
					Chat: chat, Sender: tt.sender, SenderAlt: tt.alt, IsGroup: tt.group, IsFromMe: tt.own,
				}, ID: "inbound", Timestamp: timestamp},
				Message: message, IsEdit: tt.edit,
			}
			before := posts.Load()
			replies := make(recordedAuthReplies)
			getAltJID := func(_ context.Context, sender types.JID) (types.JID, error) {
				if sender != lid {
					t.Errorf("looked up unexpected sender %v", sender)
				}
				return tt.mapped, nil
			}
			matched, err := forwardAuthCode(t.Context(), callback, replies, event, getAltJID)
			if err != nil || matched != tt.matched || (posts.Load() > before) != tt.posted {
				t.Fatalf("match = %v, posted = %v, error = %v", matched, posts.Load() > before, err)
			}
			if !tt.posted {
				if len(replies) != 0 {
					t.Fatalf("unexpected queued reply: %v", replies)
				}
				return
			}
			if got := replies[event.Info.ID]; got != chat.String()+" "+reply {
				t.Fatalf("unexpected reply: %q", got)
			}
			if matched, err := forwardAuthCode(t.Context(), callback, replies, event, getAltJID); !matched || err != nil || posts.Load() != before+1 {
				t.Fatalf("redelivery repeated the callback: match = %v, error = %v, POST count = %d", matched, err, posts.Load()-before)
			}
		})
	}
}
