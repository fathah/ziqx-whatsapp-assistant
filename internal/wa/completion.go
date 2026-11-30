package wa

import (
	"context"
	"strings"

	"ziqx/whatsapp-assistant/internal/group"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func receiveTaskCompletion(ctx context.Context, client *whatsmeow.Client, receiver Receiver, event *events.Message, ownPhone, ownLID types.JID) (bool, error) {
	completion, ok := taskCompletionEvent(event, ownPhone, ownLID)
	if !ok {
		return false, nil
	}
	if event.Message.GetEncReactionMessage() != nil {
		reaction, err := client.DecryptReaction(ctx, event)
		if err != nil || !doneReaction(reaction.GetText()) {
			return true, nil
		}
	}
	if completion.SenderAlt == "" {
		alt, err := client.Store.GetAltJID(ctx, event.Info.Sender.ToNonAD())
		if err != nil {
			return true, err
		}
		if mentionable(alt) {
			completion.SenderAlt = alt.ToNonAD().String()
		}
	}
	return receiver.EnqueueTaskCompletion(ctx, completion)
}

func taskCompletionEvent(event *events.Message, ownPhone, ownLID types.JID) (group.TaskCompletion, bool) {
	info := event.Info
	if !info.IsGroup || info.Chat.Server != types.GroupServer || info.IsFromMe || event.IsEdit || !mentionable(info.Sender) {
		return group.TaskCompletion{}, false
	}
	message := event.Message
	reaction := message.GetReactionMessage()
	encrypted := message.GetEncReactionMessage()
	var targetID, remote, author string
	isReaction := reaction != nil || encrypted != nil
	if isReaction {
		key := reaction.GetKey()
		if encrypted != nil {
			key = encrypted.GetTargetMessageKey()
		} else if !doneReaction(reaction.GetText()) {
			return group.TaskCompletion{}, false
		}
		if key.GetFromMe() {
			return group.TaskCompletion{}, false
		}
		targetID, remote, author = key.GetID(), key.GetRemoteJID(), key.GetParticipant()
	} else {
		text := strings.TrimSpace(textBody(message))
		if !strings.EqualFold(strings.TrimRight(text, ".!"), "done") {
			return group.TaskCompletion{}, false
		}
		quote := message.GetExtendedTextMessage().GetContextInfo()
		targetID, remote, author = quote.GetStanzaID(), quote.GetRemoteJID(), quote.GetParticipant()
	}
	channel := info.Chat.ToNonAD().String()
	if !isBotMessageTarget(channel, targetID, remote, author, ownPhone, ownLID) {
		return group.TaskCompletion{}, false
	}
	completion := group.TaskCompletion{
		Channel: channel, Sender: info.Sender.ToNonAD().String(), ID: info.ID,
		TargetID: targetID, Time: info.Timestamp, Reaction: isReaction,
	}
	if mentionable(info.SenderAlt) {
		completion.SenderAlt = info.SenderAlt.ToNonAD().String()
	}
	return completion, true
}

func isBotMessageTarget(channel, targetID, remote, author string, ownPhone, ownLID types.JID) bool {
	if targetID == "" || remote != "" && remote != channel {
		return false
	}
	if author == "" {
		return true
	}
	jid, err := types.ParseJID(author)
	return err == nil && mentionable(jid) && (jid.ToNonAD() == ownPhone || jid.ToNonAD() == ownLID)
}

func doneReaction(text string) bool { return strings.TrimSuffix(text, "\uFE0F") == "✅" }
