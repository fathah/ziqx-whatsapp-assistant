package wa

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"ziqx/whatsapp-assistant/internal/auth"
	"ziqx/whatsapp-assistant/internal/group"
	"ziqx/whatsapp-assistant/internal/sqlite"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
	"rsc.io/qr"
)

type Receiver interface {
	authReplyQueue
	Enqueue(context.Context, group.Message) error
	EnqueueTaskCompletion(context.Context, group.TaskCompletion) (bool, error)
	ObserveGroup(context.Context, string, string, bool) error
	BindAccount(context.Context, string) error
	TrackedFoodPollOptions(context.Context, string, string, time.Time) ([]string, error)
	RecordFoodPollVote(context.Context, group.FoodPollVote) error
}

type Adapter struct {
	path        string
	log         *slog.Logger
	wakeWord    *regexp.Regexp
	client      atomic.Pointer[whatsmeow.Client]
	syncPending atomic.Bool
	mu          sync.Mutex
	state       string
	image       []byte
	request     chan struct{}
}

func New(path, wakeWord string, log *slog.Logger) *Adapter {
	token := regexp.QuoteMeta(wakeWord)
	if name, ok := strings.CutPrefix(token, "@"); ok {
		token = `@[ \t]*` + name
	}
	pattern := `(?i)(^|[^\pL\pN_@-])` + token + `([^\pL\pN_@-]|$)`
	return &Adapter{path: path, log: log, wakeWord: regexp.MustCompile(pattern), state: "Starting", request: make(chan struct{}, 1)}
}

func (a *Adapter) State() string {
	if a.Ready() {
		return "Connected"
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state
}

func (a *Adapter) RequestPair() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.state != "Unpaired" && a.state != "Wrong account" {
		return false
	}
	a.state = "Pairing"
	a.request <- struct{}{}
	return true
}

func (a *Adapter) QR() []byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.image
}

func (a *Adapter) setState(state string) {
	a.mu.Lock()
	a.state = state
	a.image = nil
	a.mu.Unlock()
}

func (a *Adapter) Ready() bool {
	client := a.client.Load()
	return client != nil && client.IsConnected() && client.IsLoggedIn()
}

func (a *Adapter) NewMessageID() string {
	var data [12]byte
	rand.Read(data[:])
	return "3EB0" + strings.ToUpper(hex.EncodeToString(data[:]))
}

func (a *Adapter) LookupAlternateJID(ctx context.Context, address string) string {
	client := a.client.Load()
	if client == nil {
		return ""
	}
	jid, err := types.ParseJID(address)
	if err != nil || !mentionable(jid) {
		return ""
	}
	alt, err := client.Store.GetAltJID(ctx, jid)
	if err != nil || !mentionable(alt) {
		return ""
	}
	return alt.ToNonAD().String()
}

func (a *Adapter) Send(ctx context.Context, channel, id, text string, mentions []string) error {
	return a.send(ctx, channel, id, text, mentions, nil)
}

func (a *Adapter) SendReply(ctx context.Context, channel, id, text string, original group.Message, mentions ...string) error {
	quote := &waE2E.ContextInfo{
		StanzaID: proto.String(original.ID), Participant: proto.String(original.Sender),
		QuotedMessage: &waE2E.Message{Conversation: proto.String(original.Original)},
	}
	return a.send(ctx, channel, id, text, mentions, quote)
}

func (a *Adapter) send(ctx context.Context, channel, id, text string, mentions []string, quote *waE2E.ContextInfo) error {
	jid, err := types.ParseJID(channel)
	if err != nil || jid.Server != types.GroupServer && !mentionable(jid) {
		return errors.New("invalid WhatsApp chat recipient")
	}
	if len(mentions) != 0 {
		if jid.Server != types.GroupServer {
			return errors.New("mentions require a group")
		}
		var tags []string
		for _, mention := range mentions {
			jid, err := types.ParseJID(mention)
			if err != nil || !mentionable(jid) {
				return errors.New("invalid WhatsApp mention")
			}
			tags = append(tags, "@"+jid.User)
		}
		if quote == nil {
			quote = &waE2E.ContextInfo{}
		}
		quote.MentionedJID = mentions
		text = strings.Join(tags, " ") + " " + text
	}
	message := &waE2E.Message{Conversation: proto.String(text)}
	if quote != nil {
		message = &waE2E.Message{ExtendedTextMessage: &waE2E.ExtendedTextMessage{Text: proto.String(text), ContextInfo: quote}}
	}
	return a.sendMessage(ctx, jid, id, message)
}

func (a *Adapter) sendMessage(ctx context.Context, jid types.JID, id string, message *waE2E.Message) error {
	client := a.client.Load()
	if client == nil || !client.IsLoggedIn() || !client.IsConnected() {
		return errors.New("group WhatsApp connection is offline")
	}
	_, err := client.SendMessage(ctx, jid, message, whatsmeow.SendRequestExtra{ID: id, Timeout: 10 * time.Second})
	if err != nil {
		return errors.New("WhatsApp did not confirm the chat message")
	}
	return nil
}

func (a *Adapter) Run(ctx context.Context, receiver Receiver, authCallback *auth.Callback) {
	for ctx.Err() == nil {
		err := a.runStore(ctx, receiver, authCallback)
		if ctx.Err() != nil {
			return
		}
		a.log.Warn("group WhatsApp session unavailable", "error", err)
		a.setState("Unavailable")
		if !wait(ctx, 20*time.Second) {
			return
		}
	}
}

func (a *Adapter) runStore(ctx context.Context, receiver Receiver, authCallback *auth.Callback) error {
	dsn, err := sqlite.DSN(a.path)
	if err != nil {
		return err
	}
	container, err := sqlstore.New(ctx, "sqlite3", dsn, nil)
	if err != nil {
		return err
	}
	defer container.Close()
	for ctx.Err() == nil {
		device, err := container.GetFirstDevice(ctx)
		if err != nil {
			return err
		}
		client := whatsmeow.NewClient(device, nil)
		client.SynchronousAck = true
		client.InitialAutoReconnect = true
		ownPhone, ownLID := device.GetJID().ToNonAD(), device.GetLID().ToNonAD()
		if ownPhone.IsEmpty() {
			a.setState("Unpaired")
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-a.request:
			}
			if err := a.pair(ctx, client); err != nil && ctx.Err() == nil {
				a.log.Warn("group WhatsApp pairing did not finish", "error", err)
			}
			continue
		}
		if err := receiver.BindAccount(ctx, ownPhone.User); err != nil {
			if !errors.Is(err, group.ErrWrongAccount) {
				return err
			}
			a.setState("Wrong account")
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-a.request:
				if err := device.Delete(ctx); err != nil {
					return err
				}
				if err := a.pair(ctx, whatsmeow.NewClient(container.NewDevice(), nil)); err != nil && ctx.Err() == nil {
					a.log.Warn("group WhatsApp pairing did not finish", "error", err)
				}
				continue
			}
		}
		type disconnect struct {
			state string
			delay time.Duration
		}
		terminal := make(chan disconnect, 1)
		signalStop := func(reason disconnect) {
			select {
			case terminal <- reason:
			default:
			}
		}
		client.AddEventHandlerWithSuccessStatus(func(event any) bool {
			switch e := event.(type) {
			case *events.OfflineSyncPreview:
				a.syncPending.Store(e.Messages > 0)
			case *events.OfflineSyncCompleted:
				a.syncPending.Store(false)
			case *events.Disconnected:
				a.syncPending.Store(true)
			case *events.Message:
				if e.Message.GetPollUpdateMessage() != nil {
					if err := a.receiveFoodPollVote(ctx, client, receiver, e, ownPhone, ownLID); err != nil {
						a.log.Warn("food poll vote could not be saved", "error", err)
						return false
					}
					return true
				}
				if matched, err := forwardAuthCode(ctx, authCallback, receiver, e, client.Store.GetAltJID); matched {
					if err != nil {
						a.log.Warn("WhatsApp auth callback failed", "error", err)
					}
					return err == nil
				}
				currentLID := client.Store.GetLID().ToNonAD()
				if matched, err := receiveTaskCompletion(ctx, client, receiver, e, ownPhone, currentLID); matched || err != nil {
					if err != nil {
						a.log.Warn("task completion could not be saved", "error", err)
					}
					return err == nil
				}
				message, ok := a.inbound(e, ownPhone, currentLID)
				if !ok {
					message, ok = privateHistoryMessage(e)
					if !ok {
						return true
					}
				}
				if err := receiver.Enqueue(ctx, message); err != nil {
					a.log.Warn("group command could not be saved", "error", err)
					return false
				}
			case *events.JoinedGroup:
				if err := receiver.ObserveGroup(ctx, e.JID.String(), e.Name, true); err != nil {
					a.log.Warn("new group could not be saved", "error", err)
					return false
				}
			case *events.GroupInfo:
				if e.Delete != nil || containsJID(e.Leave, ownPhone, ownLID) {
					if err := receiver.ObserveGroup(ctx, e.JID.String(), "", false); err != nil {
						a.log.Warn("group departure could not be saved", "error", err)
						return false
					}
				} else if e.Name != nil {
					if err := receiver.ObserveGroup(ctx, e.JID.String(), e.Name.Name, true); err != nil {
						return false
					}
				}
			case *events.LoggedOut:
				signalStop(disconnect{"Disconnected", 2 * time.Second})
			case *events.StreamReplaced:
				signalStop(disconnect{"Session replaced", 0})
			case *events.ClientOutdated:
				signalStop(disconnect{"Update required", 0})
			case *events.TemporaryBan:
				signalStop(disconnect{"Temporarily restricted", max(e.Expire, time.Minute)})
			case *events.ConnectFailure:
				signalStop(disconnect{"Disconnected", 30 * time.Second})
			}
			return true
		})
		a.setState("Connecting")
		a.syncPending.Store(true)
		a.client.Store(client)
		err = client.ConnectContext(ctx)
		reason := disconnect{"Disconnected", 15 * time.Second}
		if err == nil {
			a.setState("Disconnected")
			select {
			case reason = <-terminal:
			case <-ctx.Done():
			}
		}
		a.client.Store(nil)
		client.Disconnect()
		if ctx.Err() == nil {
			if err != nil {
				a.log.Warn("group WhatsApp connection failed; will retry")
			}
			a.setState(reason.state)
			if reason.delay == 0 {
				<-ctx.Done()
				return ctx.Err()
			}
			if !wait(ctx, reason.delay) {
				return ctx.Err()
			}
		}
	}
	return ctx.Err()
}

func (a *Adapter) pair(ctx context.Context, client *whatsmeow.Client) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	client.InitialAutoReconnect = false
	client.EnableAutoReconnect = false
	channel, err := client.GetQRChannel(ctx)
	if err != nil {
		return err
	}
	defer client.Disconnect()
	if err := client.ConnectContext(ctx); err != nil {
		return errors.New("could not start the WhatsApp pairing connection")
	}
	for {
		var item whatsmeow.QRChannelItem
		select {
		case <-ctx.Done():
			return ctx.Err()
		case result, ok := <-channel:
			if !ok {
				return errors.New("pairing expired")
			}
			item = result
		}
		switch item.Event {
		case whatsmeow.QRChannelEventCode:
			code, err := qr.Encode(item.Code, qr.M)
			if err != nil {
				return err
			}
			code.Scale = 6
			a.mu.Lock()
			a.image = code.PNG()
			a.mu.Unlock()
		case whatsmeow.QRChannelSuccess.Event:
			return nil
		default:
			return errors.New("WhatsApp did not accept the pairing attempt")
		}
	}
}

func wait(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func mentionable(jid types.JID) bool {
	return jid.User != "" && (jid.Server == types.DefaultUserServer || jid.Server == types.HiddenUserServer ||
		jid.Server == types.HostedServer || jid.Server == types.HostedLIDServer)
}

var typedMentionMarker = regexp.MustCompile(`(?i)\[(?:member [0-9]+|mentioned person)\]`)
var numericMention = regexp.MustCompile(`@[0-9]+\b`)

func (a *Adapter) inbound(event *events.Message, ownPhone, ownLID types.JID) (group.Message, bool) {
	info := event.Info
	personal := !info.IsGroup
	if info.IsFromMe || event.IsEdit || personal && (privateViewOnce(event) || !mentionable(info.Chat) || !mentionable(info.Sender) || info.Chat.ToNonAD() != info.Sender.ToNonAD()) ||
		!personal && (info.Chat.Server != types.GroupServer || !mentionable(info.Sender)) {
		return group.Message{}, false
	}
	quote := event.Message.GetExtendedTextMessage().GetContextInfo()
	original := textBody(event.Message)
	var attachment []byte
	if personal && original == "" {
		quote, original, attachment = clientAttachment(event)
	}
	if strings.TrimSpace(original) == "" && len(attachment) == 0 || personal && isAuthCode(strings.TrimSpace(original)) {
		return group.Message{}, false
	}
	// Only native WhatsApp tags may become actionable member markers.
	body, called := replaceMention(typedMentionMarker.ReplaceAllString(original, "a group member"), a.wakeWord, "")
	var mentions []string
	seen := make(map[string]bool)
	for _, raw := range quote.GetMentionedJID() {
		jid, err := types.ParseJID(raw)
		if err != nil || !mentionable(jid) {
			continue
		}
		jid = jid.ToNonAD()
		token := regexp.MustCompile(`(^|[^\pL\pN_@])@` + regexp.QuoteMeta(jid.User) + `([^\pL\pN_@]|$)`)
		if jid == ownPhone || jid == ownLID {
			body, _ = replaceMention(body, token, "")
			called = true
		} else if !seen[jid.String()] {
			seen[jid.String()] = true
			var tagged bool
			body, tagged = replaceMention(body, token, group.MentionLabel(len(mentions)))
			if tagged {
				mentions = append(mentions, jid.String())
			}
		}
	}
	sender := info.Sender.ToNonAD()
	chat := info.Chat.ToNonAD()
	remote := quote.GetRemoteJID()
	if personal {
		preferred := info.SenderAlt.ToNonAD()
		if chat.Server == types.DefaultUserServer && preferred.Server == types.HiddenUserServer && preferred.User != "" {
			if remote == chat.String() {
				remote = preferred.String()
			}
			chat = preferred
		}
		sender = chat
		mentions = nil
		if remote == preferred.String() && mentionable(preferred) {
			remote = chat.String()
		}
	}
	body = strings.TrimRight(strings.TrimLeft(strings.TrimSpace(body), " ,.!?:;"), " ,.!:;")
	var replyTo, botQuote string
	if isBotMessageTarget(chat.String(), quote.GetStanzaID(), remote, quote.GetParticipant(), ownPhone, ownLID) {
		replyTo = quote.GetStanzaID()
		if !personal && quote.GetParticipant() != "" {
			quoted := quote.GetQuotedMessage()
			botQuote = strings.TrimSpace(numericMention.ReplaceAllString(textBody(quoted), "a group member"))
			if botQuote == "" {
				botQuote = quoted.GetPollCreationMessageV6().GetName()
			}
		}
	}
	called = called || personal && group.IsNameRequest(body)
	var quotedTask string
	if !personal && group.UsesQuotedTask(body) {
		if quote.GetStanzaID() != "" && (remote == "" || remote == chat.String()) {
			quotedTask = strings.TrimSpace(numericMention.ReplaceAllString(textBody(quote.GetQuotedMessage()), "a group member"))
		}
	}
	var quotedMessages []group.QuotedMessage
	var senderAlt string
	if !personal {
		quotedMessages = groupReplyChain(quote, chat.String(), ownPhone, ownLID)
	}
	if replyTo == "" {
		// Only genuinely unquoted private messages can use a recent client
		// conversation. Never reinterpret an invalid or foreign quote that way.
		if personal && !called {
			if quote.GetStanzaID() != "" || quote.GetQuotedMessage() != nil || remote != "" || quote.GetParticipant() != "" ||
				strings.HasPrefix(strings.TrimSpace(original), "/") {
				return group.Message{}, false
			}
		} else if len(attachment) > 0 || !called && len(quotedMessages) == 0 {
			return group.Message{}, false
		}
	}
	if !called && !personal && isAuthCode(strings.TrimSpace(original)) {
		return group.Message{}, false
	}
	if alt := info.Sender.ToNonAD(); alt != sender {
		senderAlt = alt.String()
	} else if alt := info.SenderAlt.ToNonAD(); mentionable(alt) {
		senderAlt = alt.String()
	}
	return group.Message{
		Channel: chat.String(), Sender: sender.String(), ID: info.ID, Time: info.Timestamp,
		Original: original, Body: body, QuotedTask: quotedTask, ReplyTo: replyTo, BotQuote: botQuote,
		SenderAlt: senderAlt, QuotedMessages: quotedMessages, Mentions: mentions, Personal: personal, RequireBotReply: !called, ClientAttachment: attachment,
		ClientMedia: clientMediaLabel(event.Message),
	}, true
}

func groupReplyChain(quote *waE2E.ContextInfo, chat string, ownPhone, ownLID types.JID) []group.QuotedMessage {
	var chain []group.QuotedMessage
	seen := make(map[string]bool)
	for {
		id, remote := quote.GetStanzaID(), quote.GetRemoteJID()
		if id == "" || remote != "" && remote != chat || seen[id] {
			break
		}
		seen[id] = true
		quoted := quote.GetQuotedMessage()
		text := strings.TrimSpace(numericMention.ReplaceAllString(textBody(quoted), "a group member"))
		if isAuthCode(text) {
			break
		}
		assistant := quote.GetParticipant() != "" && isBotMessageTarget(chat, id, remote, quote.GetParticipant(), ownPhone, ownLID)
		chain = append(chain, group.QuotedMessage{ID: id, Text: text, Assistant: assistant})
		quote = quoted.GetExtendedTextMessage().GetContextInfo()
	}
	return chain
}

func textBody(message *waE2E.Message) string {
	if text := message.GetConversation(); text != "" {
		return text
	}
	return message.GetExtendedTextMessage().GetText()
}

func replaceMention(body string, pattern *regexp.Regexp, replacement string) (string, bool) {
	found := false
	for {
		match := pattern.FindStringSubmatchIndex(body)
		if match == nil {
			return body, found
		}
		body = body[:match[3]] + replacement + body[match[4]:]
		found = true
	}
}

func containsJID(jids []types.JID, a, b types.JID) bool {
	for _, jid := range jids {
		jid = jid.ToNonAD()
		if jid == a || jid == b {
			return true
		}
	}
	return false
}
