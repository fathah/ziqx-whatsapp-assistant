package wa

import (
	"context"
	"errors"
	"strings"

	"ziqx/whatsapp-assistant/internal/group"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func privateViewOnce(event *events.Message) bool {
	m := event.Message
	return event.IsViewOnce || event.IsViewOnceV2 || event.IsViewOnceV2Extension ||
		m.GetImageMessage().GetViewOnce() || m.GetVideoMessage().GetViewOnce() ||
		m.GetAudioMessage().GetViewOnce() || m.GetPtvMessage().GetViewOnce()
}

func clientMediaLabel(m *waE2E.Message) string {
	switch {
	case m.GetImageMessage() != nil:
		return "Photo"
	case m.GetVideoMessage() != nil:
		return "Video"
	case m.GetDocumentMessage() != nil:
		if name := m.GetDocumentMessage().GetFileName(); name != "" {
			return "Document · " + name
		}
		return "Document"
	case m.GetAudioMessage().GetPTT():
		return "Voice note"
	case m.GetAudioMessage() != nil:
		return "Audio"
	case m.GetStickerMessage() != nil:
		return "Sticker"
	case m.GetPtvMessage() != nil:
		return "Video note"
	case m.GetContactMessage() != nil || m.GetContactsArrayMessage() != nil:
		return "Contact card"
	case m.GetLocationMessage() != nil || m.GetLiveLocationMessage() != nil:
		return "Location"
	case m.GetEventMessage() != nil:
		return "Event"
	case m.GetPollCreationMessage() != nil || m.GetPollCreationMessageV2() != nil || m.GetPollCreationMessageV3() != nil ||
		m.GetPollCreationMessageV4() != nil || m.GetPollCreationMessageV5() != nil || m.GetPollCreationMessageV6() != nil:
		return "Poll"
	case m.GetProductMessage() != nil:
		return "Product"
	case m.GetOrderMessage() != nil:
		return "Order"
	}
	return ""
}

// Manually sent messages and private replies outside the bot's routing rules
// are history only. Never run them as commands or forward them to a group.
func privateHistoryMessage(event *events.Message) (group.Message, bool) {
	info := event.Info
	chat := info.Chat.ToNonAD()
	if info.IsGroup || event.IsEdit || !mentionable(chat) || !info.IsFromMe && info.Sender.ToNonAD() != chat ||
		privateViewOnce(event) {
		return group.Message{}, false
	}
	text := textBody(event.Message)
	media := clientMediaLabel(event.Message)
	switch {
	case event.Message.GetImageMessage() != nil:
		text = event.Message.GetImageMessage().GetCaption()
	case event.Message.GetVideoMessage() != nil:
		text = event.Message.GetVideoMessage().GetCaption()
	case event.Message.GetDocumentMessage() != nil:
		text = event.Message.GetDocumentMessage().GetCaption()
	}
	if strings.TrimSpace(text) == "" && media == "" || isAuthCode(strings.TrimSpace(text)) {
		return group.Message{}, false
	}
	alt := info.SenderAlt.ToNonAD()
	if info.IsFromMe {
		alt = info.RecipientAlt.ToNonAD()
	}
	return group.Message{Channel: chat.String(), Sender: info.Sender.ToNonAD().String(), SenderAlt: alt.String(), ID: info.ID, Time: info.Timestamp,
		Personal: true, HistoryOnly: true, FromMe: info.IsFromMe, Original: text, ClientMedia: media}, true
}

// Forward only the attachment. Never copy the private quote, mentions or
// surrounding message into the group. Captions travel with the tagged text.
func clientAttachment(event *events.Message) (*waE2E.ContextInfo, string, []byte) {
	m := event.Message
	var quote *waE2E.ContextInfo
	var caption string
	out := &waE2E.Message{}
	forward := &waE2E.ContextInfo{IsForwarded: proto.Bool(true), ForwardingScore: proto.Uint32(1)}
	switch {
	case m.GetImageMessage() != nil:
		image := proto.CloneOf(m.GetImageMessage())
		quote, caption = image.ContextInfo, image.GetCaption()
		image.ContextInfo, image.Caption = forward, nil
		out.ImageMessage = image
	case m.GetVideoMessage() != nil:
		video := proto.CloneOf(m.GetVideoMessage())
		quote, caption = video.ContextInfo, video.GetCaption()
		video.ContextInfo, video.Caption = forward, nil
		out.VideoMessage = video
	case m.GetDocumentMessage() != nil:
		doc := proto.CloneOf(m.GetDocumentMessage())
		quote, caption = doc.ContextInfo, doc.GetCaption()
		doc.ContextInfo, doc.Caption = forward, nil
		out.DocumentMessage = doc
	case m.GetAudioMessage() != nil:
		audio := proto.CloneOf(m.GetAudioMessage())
		quote = audio.ContextInfo
		audio.ContextInfo = forward
		out.AudioMessage = audio
	case m.GetStickerMessage() != nil:
		sticker := proto.CloneOf(m.GetStickerMessage())
		quote = sticker.ContextInfo
		sticker.ContextInfo = forward
		out.StickerMessage = sticker
	default:
		return nil, "", nil
	}
	attachment, err := proto.Marshal(out)
	if err != nil {
		return nil, "", nil
	}
	return quote, caption, attachment
}

func (a *Adapter) SendAttachment(ctx context.Context, channel, id string, attachment []byte) error {
	jid, err := types.ParseJID(channel)
	if err != nil || jid.Server != types.GroupServer {
		return errors.New("client replies require a group")
	}
	var message waE2E.Message
	if err := proto.Unmarshal(attachment, &message); err != nil {
		return err
	}
	return a.sendMessage(ctx, jid, id, &message)
}
