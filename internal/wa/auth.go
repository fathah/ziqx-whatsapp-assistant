package wa

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"

	"ziqx/whatsapp-assistant/internal/auth"
)

func forwardAuthCode(ctx context.Context, callback *auth.Callback, event *events.Message, getAltJID func(context.Context, types.JID) (types.JID, error)) (bool, error) {
	info := event.Info
	sender := info.Sender.ToNonAD()
	if callback == nil || info.IsGroup || info.IsFromMe || event.IsEdit || !mentionable(sender) || info.Chat.ToNonAD() != sender {
		return false, nil
	}
	code := textBody(event.Message)
	if !strings.HasPrefix(code, "ZAUTH") || utf8.RuneCountInString(code) != 17 {
		return false, nil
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
	return true, callback.Send(ctx, code, phone)
}

func phoneFromJID(jid types.JID) string {
	if (jid.Server == types.DefaultUserServer || jid.Server == types.HostedServer) && auth.ValidPhone(jid.User) {
		return "+" + jid.User
	}
	return ""
}
