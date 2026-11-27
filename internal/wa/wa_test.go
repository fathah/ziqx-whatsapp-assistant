package wa

import (
	"testing"
	"time"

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
