package wa

import (
	"slices"
	"testing"
	"time"

	"ziqx/whatsapp-assistant/internal/group"

	"go.mau.fi/whatsmeow/proto/waCommon"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func TestWakeWordAndNativeAssignee(t *testing.T) {
	bot := types.NewJID("9000000001", types.DefaultUserServer)
	botLID := types.NewJID("88888888", types.HiddenUserServer)
	adapter := New("", "@ziqxy", nil)
	event := &events.Message{
		Info: types.MessageInfo{MessageSource: types.MessageSource{
			Chat: types.NewJID("123", types.GroupServer), Sender: types.NewJID("222", types.HiddenUserServer), IsGroup: true,
		}, ID: "message", Timestamp: time.Now()},
		Message: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text:        proto.String("BSNL WiFi is due, @12345678 @ziqxy."),
			ContextInfo: &waE2E.ContextInfo{MentionedJID: []string{"12345678@lid"}},
		}},
	}
	message, ok := adapter.inbound(event, bot, botLID)
	if !ok || message.Body != "BSNL WiFi is due, [member 1]" || len(message.Mentions) != 1 || message.Mentions[0] != "12345678@lid" {
		t.Fatalf("unexpected mapped mention: %+v %v", message, ok)
	}
	event.Message.ExtendedTextMessage.Text = proto.String("@ziqxy-tools hello")
	if _, ok := adapter.inbound(event, bot, botLID); ok {
		t.Fatal("a partial wake word activated the bot")
	}
	event.Message.ExtendedTextMessage.Text = proto.String("hey @ ziqxy add abdullah as client and link to ABC LLP his number is 987654321")
	if message, ok := adapter.inbound(event, bot, botLID); !ok || message.RequireBotReply ||
		message.Body != "hey  add abdullah as client and link to ABC LLP his number is 987654321" {
		t.Fatalf("spaced wake word was missed: %+v %v", message, ok)
	}
	event.Message.ExtendedTextMessage.Text = proto.String("@88888888 what is EPF?")
	event.Message.ExtendedTextMessage.ContextInfo.MentionedJID = []string{botLID.String()}
	if message, ok := adapter.inbound(event, bot, botLID); !ok || message.Body != "what is EPF?" || len(message.Mentions) != 0 {
		t.Fatalf("native bot mention failed: %+v %v", message, ok)
	}
	event.Message.ExtendedTextMessage.Text = proto.String("@ziqxy change task #1 from @12345678 to [member 1]")
	event.Message.ExtendedTextMessage.ContextInfo.MentionedJID = []string{"12345678@lid"}
	if message, ok := adapter.inbound(event, bot, botLID); !ok || message.Body != "change task #1 from [member 1] to a group member" || len(message.Mentions) != 1 {
		t.Fatalf("typed marker became a native tag: %+v %v", message, ok)
	}
}

func TestPreferredNameCommandWorksInDirectChat(t *testing.T) {
	phone := types.NewJID("919000000001", types.DefaultUserServer)
	lid := types.NewJID("111", types.HiddenUserServer)
	adapter := New("", "@ziqxy", nil)
	event := &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{
		Chat: phone, Sender: phone, SenderAlt: lid,
	}}, Message: &waE2E.Message{Conversation: proto.String("call me as Fathah")}}
	if message, ok := adapter.inbound(event, types.EmptyJID, types.EmptyJID); !ok || !message.Personal ||
		message.RequireBotReply || message.Sender != lid.String() || message.SenderAlt != phone.String() {
		t.Fatalf("direct name command did not preserve the sender's identities: %+v (%v)", message, ok)
	}
	event.Info.Chat = types.NewJID("123", types.GroupServer)
	event.Info.IsGroup = true
	if _, ok := adapter.inbound(event, types.EmptyJID, types.EmptyJID); ok {
		t.Fatal("a group message that did not address the bot was accepted")
	}
	event.Message.Conversation = proto.String("@ziqxy update my as Fathah")
	if message, ok := adapter.inbound(event, types.EmptyJID, types.EmptyJID); !ok ||
		message.Body != "update my as Fathah" || !group.IsNameRequest(message.Body) {
		t.Fatalf("group name update was not recognized: %+v (%v)", message, ok)
	}
}

func TestSelfReminderQuoteStaysInItsGroup(t *testing.T) {
	chat := types.NewJID("123", types.GroupServer)
	sender := types.NewJID("222", types.HiddenUserServer)
	adapter := New("", "@ziqxy", nil)
	quote := &waE2E.ContextInfo{StanzaID: proto.String("earlier"),
		QuotedMessage: &waE2E.Message{Conversation: proto.String("Send the invoice to @111222333")}}
	event := &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: sender, IsGroup: true}},
		Message: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text: proto.String("@ziqxy remind me to do this tomorrow at 9am"), ContextInfo: quote,
		}}}
	message, ok := adapter.inbound(event, types.EmptyJID, types.EmptyJID)
	if !ok || message.Sender != sender.String() || message.QuotedTask != "Send the invoice to a group member" {
		t.Fatalf("did not capture same-group task quote: %+v (%v)", message, ok)
	}
	quote.RemoteJID = proto.String("999@g.us")
	if message, ok := adapter.inbound(event, types.EmptyJID, types.EmptyJID); !ok || message.QuotedTask != "" {
		t.Fatalf("cross-group quote got through: %+v (%v)", message, ok)
	}
	quote.RemoteJID = proto.String(chat.String())
	event.Message.ExtendedTextMessage.Text = proto.String("@ziqxy remind me to send another invoice tomorrow at 9am")
	if message, ok := adapter.inbound(event, types.EmptyJID, types.EmptyJID); !ok || message.QuotedTask != "" {
		t.Fatalf("unneeded quote got through: %+v (%v)", message, ok)
	}
}

func TestQuotedAssignmentWithNativeBotMention(t *testing.T) {
	const list = "• Import price 500 shows as .50\n• Tag POS orders separately\n• Cashfree payment"
	bot := types.NewJID("111", types.HiddenUserServer)
	chat := types.NewJID("123", types.GroupServer)
	sender := types.NewJID("222", types.HiddenUserServer)
	adapter := New("", "@ziqxy", nil)
	quote := &waE2E.ContextInfo{StanzaID: proto.String("bugs"), Participant: proto.String(sender.String()),
		MentionedJID: []string{bot.String()}, QuotedMessage: &waE2E.Message{Conversation: proto.String(list)}}
	event := &events.Message{Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: sender, IsGroup: true}},
		Message: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text: proto.String("@111 assign me these today 9am"), ContextInfo: quote,
		}}}
	message, ok := adapter.inbound(event, types.EmptyJID, bot)
	if !ok || message.Body != "assign me these today 9am" || message.QuotedTask != list || len(message.Mentions) != 0 {
		t.Fatalf("did not capture the quoted list: %+v (%v)", message, ok)
	}
	quote.RemoteJID = proto.String("999@g.us")
	if message, ok := adapter.inbound(event, types.EmptyJID, bot); !ok || message.QuotedTask != "" {
		t.Fatalf("cross-group quote got through: %+v (%v)", message, ok)
	}
}

func TestWhatsAppReplyAddressesZiqxy(t *testing.T) {
	bot := types.NewJID("919000000001", types.DefaultUserServer)
	botLID := types.NewJID("111", types.HiddenUserServer)
	chat := types.NewJID("123", types.GroupServer)
	sender := types.NewJID("222", types.HiddenUserServer)
	adapter := New("", "@ziqxy", nil)
	for _, tc := range []struct {
		name, text, messageID, author, remote string
		accept                                bool
		wantTarget                            string
	}{
		{"reply to bot", "set this as P1??", "target", botLID.String(), chat.String(), true, "target"},
		{"optional wake word", "@ziqxy set this as p2", "target", bot.String(), "", true, "target"},
		{"no quote", "set this as P1", "", "", "", false, ""},
		{"quote from another member", "@333 I will send", "target", sender.String(), chat.String(), true, ""},
		{"quote from another group", "set this as P1", "target", bot.String(), "999@g.us", false, ""},
		{"ordinary reply", "Can you explain that?", "target", bot.String(), chat.String(), true, "target"},
		{"quote with no author", "Can you explain that?", "target", "", chat.String(), true, "target"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			event := &events.Message{
				Info: types.MessageInfo{MessageSource: types.MessageSource{Chat: chat, Sender: sender, IsGroup: true}},
				Message: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
					Text: proto.String(tc.text), ContextInfo: &waE2E.ContextInfo{
						StanzaID: proto.String(tc.messageID), Participant: proto.String(tc.author), RemoteJID: proto.String(tc.remote),
						QuotedMessage: &waE2E.Message{Conversation: proto.String("Here is my answer, @12345678")},
					},
				}},
			}
			if tc.name == "quote from another member" {
				event.Message.ExtendedTextMessage.ContextInfo.MentionedJID = []string{"333@lid"}
			}
			message, ok := adapter.inbound(event, bot, botLID)
			if ok != tc.accept || message.ReplyTo != tc.wantTarget {
				t.Fatalf("unexpected priority reply: %+v (%v)", message, ok)
			}
			if ok && (message.RequireBotReply != (tc.name != "optional wake word") ||
				tc.wantTarget != "" && tc.author != "" && message.BotQuote != "Here is my answer, a group member" ||
				(tc.author == "" || tc.wantTarget == "") && message.BotQuote != "") {
				t.Fatalf("unexpected quoted context: %+v", message)
			}
			if tc.name == "quote from another member" && (len(message.QuotedMessages) != 1 || message.QuotedMessages[0].ID != "target") {
				t.Fatalf("lost member reply link: %+v", message)
			}
		})
	}
}

func TestWhatsAppIncludesNestedQuotesInTheSameGroup(t *testing.T) {
	bot := types.NewJID("111", types.HiddenUserServer)
	sender := types.NewJID("222", types.HiddenUserServer)
	chat := types.NewJID("123", types.GroupServer)
	ancestor := &waE2E.ContextInfo{StanzaID: proto.String("ancestor"), RemoteJID: proto.String("999@g.us"),
		QuotedMessage: &waE2E.Message{Conversation: proto.String("Other group")}}
	parent := &waE2E.ContextInfo{StanzaID: proto.String("parent"), Participant: proto.String(sender.String()),
		QuotedMessage: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
			Text: proto.String("Deploy the website"), ContextInfo: ancestor,
		}}}
	message := &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
		Text: proto.String("8:30"), ContextInfo: &waE2E.ContextInfo{
			StanzaID: proto.String("question"), Participant: proto.String(bot.String()),
			QuotedMessage: &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{
				Text: proto.String("What time?"), ContextInfo: parent,
			}},
		}}}
	event := &events.Message{Message: message, Info: types.MessageInfo{MessageSource: types.MessageSource{
		Chat: chat, Sender: sender, IsGroup: true,
	}}}
	got, ok := New("", "@ziqxy", nil).inbound(event, types.EmptyJID, bot)
	want := []group.QuotedMessage{{ID: "question", Text: "What time?", Assistant: true}, {ID: "parent", Text: "Deploy the website"}}
	if !ok || got.ReplyTo != "question" || !slices.Equal(got.QuotedMessages, want) {
		t.Fatalf("unexpected nested quotes: %+v (%v)", got, ok)
	}
}

func TestNativeTaskCompletionTarget(t *testing.T) {
	botPhone := types.NewJID("919000000001", types.DefaultUserServer)
	botLID := types.NewJID("111", types.HiddenUserServer)
	chat := types.NewJID("123", types.GroupServer)
	info := types.MessageInfo{MessageSource: types.MessageSource{
		Chat: chat, Sender: types.NewJID("222", types.HiddenUserServer),
		SenderAlt: types.NewJID("919000000002", types.DefaultUserServer), IsGroup: true,
	}, ID: "incoming", Timestamp: time.Now()}
	quote := func(text, author, remote string) *waE2E.Message {
		return &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String(text),
			ContextInfo: &waE2E.ContextInfo{StanzaID: proto.String("target"), Participant: proto.String(author), RemoteJID: proto.String(remote)}}}
	}
	react := func(text, author, remote string, fromMe bool) *waE2E.Message {
		return &waE2E.Message{ReactionMessage: &waE2E.ReactionMessage{Text: proto.String(text), Key: &waCommon.MessageKey{
			ID: proto.String("target"), Participant: proto.String(author), RemoteJID: proto.String(remote), FromMe: proto.Bool(fromMe)}}}
	}
	for _, tc := range []struct {
		name     string
		message  *waE2E.Message
		accept   bool
		reaction bool
	}{
		{"quoted done", quote("Done!", botPhone.String(), ""), true, false},
		{"done as a question", quote("done?", botPhone.String(), ""), false, false},
		{"plain done", &waE2E.Message{Conversation: proto.String("done")}, false, false},
		{"quoted member", quote("done", info.Sender.String(), ""), false, false},
		{"cross-group quote", quote("done", botPhone.String(), "999@g.us"), false, false},
		{"check reaction", react("✅", botLID.String(), chat.String(), false), true, true},
		{"thumbs up", react("👍", botLID.String(), chat.String(), false), false, false},
		{"removed reaction", react("", botLID.String(), chat.String(), false), false, false},
		{"reaction on own message", react("✅", botLID.String(), chat.String(), true), false, false},
		{"reaction on another chat", react("✅", botLID.String(), "999@g.us", false), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			event := &events.Message{Info: info, Message: tc.message}
			got, ok := taskCompletionEvent(event, botPhone, botLID)
			if ok != tc.accept || ok && (got.TargetID != "target" || got.Channel != chat.String() || got.Sender != info.Sender.String() ||
				got.SenderAlt != info.SenderAlt.String() || got.Reaction != tc.reaction) {
				t.Fatalf("unexpected completion event: %+v (%v)", got, ok)
			}
		})
	}
}
