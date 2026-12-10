package wa

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"ziqx/whatsapp-assistant/internal/group"
	"ziqx/whatsapp-assistant/internal/sqlite"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

var foodPollTestOptions = []string{"Breakfast", "Morning Tea", "Lunch", "Evening Tea", "Dinner"}

func TestNativeFoodPollPayload(t *testing.T) {
	closes := time.Date(2026, 12, 7, 6, 30, 0, 0, time.UTC)
	secret := bytes.Repeat([]byte{7}, 32)
	const title = "Food for 8th Dec, Tue"
	payload, err := proto.Marshal(foodPollMessage(title, closes, secret, foodPollTestOptions))
	if err != nil {
		t.Fatal(err)
	}
	message := &waE2E.Message{}
	if err := proto.Unmarshal(payload, message); err != nil {
		t.Fatal(err)
	}
	poll := message.GetPollCreationMessageV6()
	if message.GetPollCreationMessage() != nil || poll.GetEndTime() != closes.UnixMilli() || poll.GetName() != title ||
		poll.GetSelectableOptionsCount() != 5 || !bytes.Equal(message.GetMessageContextInfo().GetMessageSecret(), secret) {
		t.Fatalf("unexpected poll payload: %v", poll)
	}
	var labels []string
	for _, option := range poll.GetOptions() {
		labels = append(labels, option.GetOptionName())
	}
	if !slices.Equal(labels, foodPollTestOptions) {
		t.Fatalf("unexpected poll options: %v", labels)
	}
}

func TestFoodPollEncryptedVoteAndWithdrawal(t *testing.T) {
	ctx := t.Context()
	dsn, err := sqlite.DSN(filepath.Join(t.TempDir(), "whatsapp.db"))
	if err != nil {
		t.Fatal(err)
	}
	container, err := sqlstore.New(ctx, "sqlite3", dsn, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer container.Close()
	chat := types.NewJID("100", types.GroupServer)
	botPhone := types.NewJID("910000000001", types.DefaultUserServer)
	botLID := types.NewJID("111", types.HiddenUserServer)
	voterPhone := types.NewJID("910000000002", types.DefaultUserServer)
	voterLID := types.NewJID("222", types.HiddenUserServer)
	const pollID = "poll-id"
	secret := bytes.Repeat([]byte{7}, 32)
	newClient := func(phone, lid types.JID) *whatsmeow.Client {
		t.Helper()
		device := container.NewDevice()
		device.ID, device.LID = &phone, lid
		device.Account = &waAdv.ADVSignedDeviceIdentity{
			Details: []byte{0}, AccountSignature: make([]byte, 64),
			AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64),
		}
		if err := device.Save(ctx); err != nil {
			t.Fatal(err)
		}
		if err := device.MsgSecrets.PutMessageSecret(ctx, chat, botLID, pollID, secret); err != nil {
			t.Fatal(err)
		}
		return whatsmeow.NewClient(device, nil)
	}
	bot := newClient(botPhone, botLID)
	voter := newClient(voterPhone, voterLID)
	adapter := New("", "@ziqxy", slog.New(slog.NewTextHandler(io.Discard, nil)))
	receiver := &foodPollVoteReceiver{options: foodPollTestOptions}
	timestamp := time.Date(2026, 12, 7, 10, 49, 0, 0, time.UTC)
	pollInfo := &types.MessageInfo{ID: pollID, MessageSource: types.MessageSource{Chat: chat, Sender: botLID, IsGroup: true}}
	for _, tc := range []struct {
		options []string
		want    uint8
		saved   bool
	}{
		{[]string{"Breakfast", "Dinner"}, 17, true},
		{[]string{"Morning Tea", "Evening Tea"}, 10, true},
		{foodPollTestOptions, 31, true},
		{[]string{"Lunch", "Lunch"}, 0, false},
		{[]string{"Other"}, 0, false},
		{nil, 0, true},
	} {
		message, err := voter.BuildPollVote(ctx, pollInfo, tc.options)
		if err != nil {
			t.Fatal(err)
		}
		event := &events.Message{Info: types.MessageInfo{
			ID: "vote-id", Timestamp: timestamp,
			MessageSource: types.MessageSource{Chat: chat, Sender: voterLID, IsGroup: true},
		}, Message: message}
		receiver.vote = nil
		if err := adapter.receiveFoodPollVote(ctx, bot, receiver, event, botPhone, botLID); err != nil {
			t.Fatal(err)
		}
		if !tc.saved {
			if receiver.vote != nil {
				t.Fatalf("invalid selections were saved: %v", tc.options)
			}
			continue
		}
		got := receiver.vote
		if got == nil || got.Meals != tc.want || got.Channel != chat.String() || got.Voter != voterLID.String() ||
			got.PollID != pollID || !got.Time.Equal(timestamp) {
			t.Fatalf("choices %v produced %+v", tc.options, got)
		}
	}
}

type foodPollVoteReceiver struct {
	Receiver
	options []string
	vote    *group.FoodPollVote
}

func (r *foodPollVoteReceiver) TrackedFoodPollOptions(_ context.Context, _, _ string, _ time.Time) ([]string, error) {
	return r.options, nil
}

func (r *foodPollVoteReceiver) RecordFoodPollVote(_ context.Context, vote group.FoodPollVote) error {
	r.vote = &vote
	return nil
}
