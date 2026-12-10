package wa

import (
	"context"
	"errors"
	"slices"
	"time"

	"ziqx/whatsapp-assistant/internal/group"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func (a *Adapter) FoodPollSyncPending() bool { return a.syncPending.Load() || !a.Ready() }

func (a *Adapter) foodPollGroup(ctx context.Context, channel, name string) (*whatsmeow.Client, *types.GroupInfo, error) {
	jid, err := types.ParseJID(channel)
	if err != nil || jid.Server != types.GroupServer || jid.User == "" {
		return nil, nil, errors.New("invalid food poll group")
	}
	client := a.client.Load()
	if client == nil || !client.IsLoggedIn() || !client.IsConnected() {
		return nil, nil, errors.New("group WhatsApp connection is offline")
	}
	info, err := client.GetGroupInfo(ctx, jid)
	if err != nil {
		return nil, nil, errors.New("could not check the food poll group")
	}
	if info.Name != name || info.JID != jid {
		return nil, nil, errors.New("the approved food poll group no longer matches")
	}
	return client, info, nil
}

func (a *Adapter) SendFoodPoll(ctx context.Context, channel, name, id, title string, closes time.Time, secret []byte, labels []string) error {
	client, info, err := a.foodPollGroup(ctx, channel, name)
	if err != nil {
		return err
	}
	_, err = client.SendMessage(ctx, info.JID, foodPollMessage(title, closes, secret, labels), whatsmeow.SendRequestExtra{
		ID: id, Timeout: 10 * time.Second,
	})
	if err != nil {
		return errors.New("WhatsApp did not confirm the food poll")
	}
	return nil
}

func foodPollMessage(title string, closes time.Time, secret []byte, labels []string) *waE2E.Message {
	options := make([]*waE2E.PollCreationMessage_Option, len(labels))
	for i, label := range labels {
		options[i] = &waE2E.PollCreationMessage_Option{OptionName: proto.String(label)}
	}
	return &waE2E.Message{
		// Polls with a deadline use the extended (V6) creation message.
		PollCreationMessageV6: &waE2E.PollCreationMessage{
			Name:                   proto.String(title),
			Options:                options,
			SelectableOptionsCount: proto.Uint32(uint32(len(options))),
			EndTime:                proto.Int64(closes.UnixMilli()),
		},
		MessageContextInfo: &waE2E.MessageContextInfo{MessageSecret: secret},
	}
}

func (a *Adapter) FoodPollMembers(ctx context.Context, channel, name string) (map[string]string, error) {
	_, info, err := a.foodPollGroup(ctx, channel, name)
	if err != nil {
		return nil, err
	}
	return foodPollMemberMentions(info.Participants), nil
}

func foodPollMemberMentions(participants []types.GroupParticipant) map[string]string {
	members := make(map[string]string, len(participants))
	for _, participant := range participants {
		jid := participant.JID.ToNonAD()
		if !mentionable(jid) {
			continue
		}
		for _, alias := range []types.JID{jid, participant.PhoneNumber.ToNonAD(), participant.LID.ToNonAD()} {
			if mentionable(alias) {
				members[alias.String()] = jid.String()
			}
		}
	}
	return members
}

func (a *Adapter) receiveFoodPollVote(ctx context.Context, client *whatsmeow.Client, receiver Receiver, event *events.Message, ownPhone, ownLID types.JID) error {
	info := event.Info
	update := event.Message.GetPollUpdateMessage()
	key := update.GetPollCreationMessageKey()
	author, _ := types.ParseJID(key.GetParticipant())
	if !info.IsGroup || info.IsFromMe || event.IsEdit || info.Chat.Server != types.GroupServer ||
		!mentionable(info.Sender) || key.GetFromMe() || key.GetID() == "" || key.GetRemoteJID() != info.Chat.String() ||
		author.IsEmpty() || author.ToNonAD() != ownPhone && author.ToNonAD() != ownLID || update.GetVote() == nil {
		return nil
	}
	channel, pollID := info.Chat.String(), key.GetID()
	options, err := receiver.TrackedFoodPollOptions(ctx, channel, pollID, info.Timestamp)
	if err != nil || len(options) == 0 {
		return err
	}
	vote, err := client.DecryptPollVote(ctx, event)
	if err != nil {
		a.log.Debug("could not decrypt a tracked food poll vote")
		return nil
	}
	meals, ok := foodPollSelections(vote.GetSelectedOptions(), options)
	if !ok {
		return nil
	}
	voter := info.Sender.ToNonAD()
	if info.SenderAlt.Server == types.HiddenUserServer {
		voter = info.SenderAlt.ToNonAD()
	} else if voter.Server == types.DefaultUserServer {
		lid, err := client.Store.LIDs.GetLIDForPN(ctx, voter)
		if err != nil {
			return err
		}
		if !lid.IsEmpty() {
			voter = lid.ToNonAD()
		}
	}
	return receiver.RecordFoodPollVote(ctx, group.FoodPollVote{
		Channel: channel, PollID: pollID, Voter: voter.String(), EventID: info.ID, Time: info.Timestamp,
		SenderTime: update.GetSenderTimestampMS(), Meals: meals,
	})
}

func foodPollSelections(hashes [][]byte, labels []string) (uint8, bool) {
	options := whatsmeow.HashPollOptions(labels)
	var meals uint8
	for _, hash := range hashes {
		index := slices.IndexFunc(options, func(option []byte) bool {
			return slices.Equal(option, hash)
		})
		if index < 0 || meals&(1<<index) != 0 {
			return 0, false
		}
		meals |= 1 << index
	}
	return meals, true
}
