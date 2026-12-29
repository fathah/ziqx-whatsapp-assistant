package wa

import (
	"testing"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func TestPrivateClientReplyAndAttachment(t *testing.T) {
	bot := types.NewJID("111", types.DefaultUserServer)
	phone := types.NewJID("919876543210", types.DefaultUserServer)
	lid := types.NewJID("888", types.HiddenUserServer)
	quote := &waE2E.ContextInfo{StanzaID: proto.String("outbound"), Participant: proto.String(bot.String()),
		RemoteJID: proto.String(phone.String()), QuotedMessage: &waE2E.Message{Conversation: proto.String("Private quote")}}
	event := &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: lid, Sender: lid, SenderAlt: phone}},
		Message: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String("Payment sent!"), ContextInfo: quote}}}
	a := New("", "@ziqxy", nil)
	reply, ok := a.inbound(event, bot, types.EmptyJID)
	if !ok || !reply.Personal || reply.ReplyTo != "outbound" || reply.SenderAlt != phone.String() || reply.Original != "Payment sent!" || !reply.RequireBotReply {
		t.Fatalf("private text reply: %+v", reply)
	}
	event.Message.ExtendedTextMessage.Text = proto.String("ZAUTHAB12CD34EF56")
	if _, ok := a.inbound(event, bot, types.EmptyJID); ok {
		t.Fatal("verification code accepted as client reply")
	}
	event.Message = &waE2E.Message{ImageMessage: &waE2E.ImageMessage{
		ContextInfo: quote, Caption: proto.String("Receipt"), DirectPath: proto.String("/sample/image")}}
	reply, ok = a.inbound(event, bot, types.EmptyJID)
	if !ok || reply.ReplyTo != "outbound" || reply.Original != "Receipt" {
		t.Fatalf("private image: %+v", reply)
	}
	var forwarded waE2E.Message
	if err := proto.Unmarshal(reply.ClientAttachment, &forwarded); err != nil {
		t.Fatal(err)
	}
	image := forwarded.GetImageMessage()
	if image.GetDirectPath() != "/sample/image" || image.GetCaption() != "" || !image.GetContextInfo().GetIsForwarded() ||
		image.GetContextInfo().GetQuotedMessage() != nil || image.GetContextInfo().GetParticipant() != "" || image.GetContextInfo().GetRemoteJID() != "" {
		t.Fatalf("forwarded image lost payload or leaked context: %+v", image)
	}
	event.IsViewOnce = true
	if _, ok := a.inbound(event, bot, types.EmptyJID); ok {
		t.Fatal("view-once attachment allowed")
	}
	event.IsViewOnce = false
	event.Message = &waE2E.Message{AudioMessage: &waE2E.AudioMessage{ContextInfo: quote, PTT: proto.Bool(true)}}
	if m, ok := a.inbound(event, bot, types.EmptyJID); !ok || len(m.ClientAttachment) == 0 || m.ReplyTo != "outbound" {
		t.Fatal("quoted voice note lost")
	}
	quote.Participant = proto.String(phone.String())
	if _, ok := a.inbound(event, bot, types.EmptyJID); ok {
		t.Fatal("reply to someone else accepted")
	}
	quote.Participant = nil
	quote.RemoteJID = proto.String("999@g.us")
	if _, ok := a.inbound(event, bot, types.EmptyJID); ok {
		t.Fatal("cross-chat attachment accepted")
	}
	quote.RemoteJID = nil
	quote.StanzaID = nil
	if _, ok := a.inbound(event, bot, types.EmptyJID); ok {
		t.Fatal("malformed quote treated as an unquoted attachment")
	}
	event.Message.AudioMessage.ContextInfo = nil
	if m, ok := a.inbound(event, bot, types.EmptyJID); !ok || !m.RequireBotReply || m.ReplyTo != "" || len(m.ClientAttachment) == 0 {
		t.Fatal("unquoted voice note lost")
	}
	event.Message = &waE2E.Message{Conversation: proto.String("I'll pay tonight")}
	if m, ok := a.inbound(event, bot, types.EmptyJID); !ok || !m.RequireBotReply || m.ReplyTo != "" || m.Original != "I'll pay tonight" {
		t.Fatalf("ordinary client text lost: %+v", m)
	}
	event.Message.Conversation = proto.String("@ziqxy my tasks")
	if m, ok := a.inbound(event, bot, types.EmptyJID); !ok || m.RequireBotReply {
		t.Fatal("assistant request became a client reply")
	}
	event.Message.Conversation = proto.String("ZAUTHAB12CD34EF56")
	if _, ok := a.inbound(event, bot, types.EmptyJID); ok {
		t.Fatal("unquoted verification code accepted")
	}
}

func TestPrivateHistoryOnly(t *testing.T) {
	lid := types.NewJID("456", types.HiddenUserServer)
	phone := types.NewJID("919876543210", types.DefaultUserServer)
	own := types.NewJID("123", types.DefaultUserServer)
	event := &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: lid, Sender: own, RecipientAlt: phone, IsFromMe: true}},
		Message: &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{FileName: proto.String("report.pdf"), Caption: proto.String("See attached")}}}
	m, ok := privateHistoryMessage(event)
	if !ok || !m.HistoryOnly || !m.FromMe || m.SenderAlt != phone.String() || m.Channel != lid.String() || m.Original != "See attached" || m.ClientMedia != "Document · report.pdf" {
		t.Fatalf("manual message: %+v", m)
	}
	event.IsViewOnce = true
	if _, ok := privateHistoryMessage(event); ok {
		t.Fatal("saved view-once media")
	}
	event.IsViewOnce = false
	event.Message = &waE2E.Message{Conversation: proto.String("ZAUTHAB12CD34EF56")}
	if _, ok := privateHistoryMessage(event); ok {
		t.Fatal("saved verification code")
	}
	event.Info.IsGroup = true
	event.Message.Conversation = proto.String("private")
	if _, ok := privateHistoryMessage(event); ok {
		t.Fatal("saved group chat")
	}
	event.Info.IsGroup = false
	event.Info.IsFromMe = false
	if _, ok := privateHistoryMessage(event); ok {
		t.Fatal("accepted a mismatched private sender")
	}
}
