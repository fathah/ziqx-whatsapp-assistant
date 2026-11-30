package wa

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"ziqx/whatsapp-assistant/internal/auth"
)

type authReplyQueue interface {
	HasAuthReply(context.Context, string) (bool, error)
	QueueAuthReply(context.Context, string, string, string, time.Time) error
}

func forwardAuthCode(ctx context.Context, callback *auth.Callback, replies authReplyQueue, event *events.Message, getAltJID func(context.Context, types.JID) (types.JID, error)) (bool, error) {
	info := event.Info
	sender := info.Sender.ToNonAD()
	if callback == nil || info.IsGroup || info.IsFromMe || event.IsEdit || !mentionable(sender) || info.Chat.ToNonAD() != sender {
		return false, nil
	}
	code := textBody(event.Message)
	if !isAuthCode(code) {
		return false, nil
	}
	now := time.Now()
	expires := info.Timestamp.Add(24 * time.Hour)
	if info.ID == "" || info.Timestamp.After(now.Add(2*time.Minute)) || !now.Before(expires) {
		return true, nil
	}
	if exists, err := replies.HasAuthReply(ctx, info.ID); err != nil || exists {
		return true, err
	}
	phone := phoneFromJID(sender)
	if phone == "" {
		phone = phoneFromJID(info.SenderAlt)
	}
	if phone == "" && (sender.Server == types.HiddenUserServer || sender.Server == types.HostedLIDServer) {
		sender.Server = types.HiddenUserServer
		mapped, err := getAltJID(ctx, sender)
		if err != nil {
			return true, errors.New("could not look up the WhatsApp sender's phone number")
		}
		phone = phoneFromJID(mapped)
	}
	if phone == "" {
		return true, nil
	}
	response, err := callback.Send(ctx, code, phone)
	if err != nil {
		return true, err
	}
	return true, replies.QueueAuthReply(ctx, info.ID, info.Chat.ToNonAD().String(), response.Message, expires)
}

func isAuthCode(text string) bool {
	return strings.HasPrefix(text, "ZAUTH") && utf8.RuneCountInString(text) == 17
}

func phoneFromJID(jid types.JID) string {
	if (jid.Server == types.DefaultUserServer || jid.Server == types.HostedServer) && auth.ValidPhone(jid.User) {
		return "+" + jid.User
	}
	return ""
}
