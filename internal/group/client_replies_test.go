package group

import (
	"context"
	"strings"
	"testing"
	"time"
)

const clientPhoneJID = "919876543210@s.whatsapp.net"

func (d *draftTest) contactFrom(chat, admin, request string) string {
	d.t.Helper()
	ctx := d.t.Context()
	post := func(id, text, parent string) {
		d.t.Helper()
		if err := d.Enqueue(ctx, Message{Channel: chat, Sender: admin, ID: id, Original: text, Body: text, Time: time.Now(), ReplyTo: parent, RequireBotReply: parent != ""}); err != nil {
			d.t.Fatal(err)
		}
		if ok, err := d.process(ctx); err != nil || !ok {
			d.t.Fatalf("process %s: %v %v", id, ok, err)
		}
	}
	post("request-"+chat, request, "")
	if ok, err := d.sendReply(ctx); err != nil || !ok {
		d.t.Fatalf("draft: %v %v", ok, err)
	}
	draft := d.sender.sent[len(d.sender.sent)-1]
	post("approve-"+chat, "yes", draft.id)
	if request == remindPayment {
		if ok, err := d.sendReply(ctx); err != nil || !ok {
			d.t.Fatalf("scheduled: %v %v", ok, err)
		}
		if _, err := d.DB.Exec("UPDATE client_drafts SET due_at=1,retry_at=1 WHERE status='queued'"); err != nil {
			d.t.Fatal(err)
		}
	}
	d.dispatch(true)
	out := d.sender.sent[len(d.sender.sent)-1]
	if out.chat != clientPhoneJID {
		d.t.Fatalf("outbound client message: %+v", out)
	}
	if request != remindPayment {
		if ok, err := d.sendReply(ctx); err != nil || !ok {
			d.t.Fatalf("notice: %v %v", ok, err)
		}
	}
	return out.id
}

func privateReply(id, parent, text string) Message {
	return Message{Personal: true, Channel: clientPhoneJID, Sender: clientPhoneJID, ID: id, ReplyTo: parent, RequireBotReply: true, Time: time.Now(), Original: text, Body: text}
}

func (d *draftTest) forward(want bool) {
	d.t.Helper()
	if ok, err := d.sendClientReply(d.t.Context()); err != nil || ok != want {
		d.t.Fatalf("forward %v, want %v (%v)", ok, want, err)
	}
}

func TestClientReplyRoutesOnlyToOriginalGroupAndRequester(t *testing.T) {
	d := newDraftTest(t)
	ctx := t.Context()
	const otherGroup, otherAdmin = "222@g.us", "222@lid"
	addFoodPollTestGroup(t, d.Service, otherGroup, "Accounts", true)
	first := d.contactFrom(draftGroup, draftAdmin, askUpdate)
	second := d.contactFrom(otherGroup, otherAdmin, remindPayment)
	put := func(m Message) {
		t.Helper()
		if err := d.Enqueue(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	// An unrelated sender cannot route arbitrary content by quoting a known ID.
	impostor := privateReply("bad", first, "unrelated")
	impostor.Channel, impostor.Sender = "123@s.whatsapp.net", "123@s.whatsapp.net"
	put(impostor)
	put(privateReply("wrong-id", "unknown", "private text"))
	d.forward(false)
	reply := privateReply("first", first, "@ziqxy /task add This is a reply, not a command!")
	reply.RequireBotReply = false
	reply.Channel, reply.Sender, reply.SenderAlt = "888@lid", "888@lid", clientPhoneJID
	put(reply)
	put(reply)
	if worked, err := d.process(ctx); err != nil || worked {
		t.Fatalf("client response entered command handling: %v %v", worked, err)
	}
	check := func(chat, who, body string) {
		t.Helper()
		d.forward(true)
		got := d.sender.sent[len(d.sender.sent)-1]
		if got.chat != chat || len(got.mentions) != 1 || got.mentions[0] != who || d.sender.original.ID != "request-"+chat || d.sender.original.Sender != who ||
			!strings.Contains(got.text, "Abdullah replied") || !strings.HasSuffix(got.text, body) {
			t.Fatalf("incorrect client relay: %+v, quoted %+v", got, d.sender.original)
		}
	}
	check(draftGroup, draftAdmin, reply.Original)
	put(reply)
	d.forward(false)
	put(privateReply("second", second, "Paid!"))
	check(otherGroup, otherAdmin, "Paid!")
	d.LookupAlternateJID = func(context.Context, string) string { return clientPhoneJID }
	reply.ID, reply.Original, reply.SenderAlt = "follow-up", "Almost ready.", ""
	put(reply)
	check(draftGroup, draftAdmin, reply.Original)
	d.forward(false)
	var count int
	if err := d.DB.QueryRow("SELECT COUNT(*) FROM inbox WHERE channel IN ('888@lid',?)", clientPhoneJID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("reply entered private memory: %d %v", count, err)
	}
}

func TestClientReplyDeliveryAndRevocation(t *testing.T) {
	d := newDraftTest(t)
	ctx := t.Context()
	id := d.contactFrom(draftGroup, draftAdmin, askUpdate)
	m := privateReply("proof", id, "Attached")
	m.ClientAttachment = []byte("sample receipt")
	if err := d.Enqueue(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err := d.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	d.forward(false)
	if err := d.SetPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
	d.sender.fail = true
	d.forward(true)
	failed := d.sender.sent[len(d.sender.sent)-1]
	d.forward(false)
	d.sender.fail = false
	if _, err := d.DB.Exec("UPDATE client_replies SET retry_at=1"); err != nil {
		t.Fatal(err)
	}
	d.forward(true)
	if sent := d.sender.sent[len(d.sender.sent)-1]; sent.id != failed.id || len(sent.mentions) != 1 || sent.mentions[0] != draftAdmin {
		t.Fatalf("retry: %+v", sent)
	}
	d.forward(true)
	if sent := d.sender.sent[len(d.sender.sent)-1]; sent.chat != draftGroup || sent.text != "sample receipt" || sent.id == failed.id {
		t.Fatalf("attachment: %+v", sent)
	}
	d.forward(false)
	var cleared bool
	if err := d.DB.QueryRow("SELECT text IS NULL AND attachment IS NULL FROM client_replies").Scan(&cleared); err != nil || !cleared {
		t.Fatalf("retained private payload: %v", err)
	}
	if err := d.Enqueue(ctx, privateReply("pending", id, "queued")); err != nil {
		t.Fatal(err)
	}
	for _, allowed := range []bool{false, true} {
		if err := d.SetApproval(ctx, draftGroup, allowed); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Enqueue(ctx, privateReply("late", id, "old thread")); err != nil {
		t.Fatal(err)
	}
	d.forward(false)
}

func (d *draftTest) receiveClient(m Message) {
	d.t.Helper()
	if err := d.Enqueue(d.t.Context(), m); err != nil {
		d.t.Fatal(err)
	}
}

func TestUnquotedClientMessagesNeedOneRecentDestination(t *testing.T) {
	d := newDraftTest(t)
	ctx := t.Context()
	d.receiveClient(privateReply("before", "", "unrelated"))
	d.forward(false)
	parent := d.contactFrom(draftGroup, draftAdmin, remindPayment)
	old := privateReply("older", "", "sent before the reminder")
	old.Time = old.Time.Add(-time.Minute)
	d.receiveClient(old)
	d.receiveClient(privateReply("foreign", "unknown", "wrong quote"))
	other := privateReply("stranger", "", "unrelated")
	other.Sender, other.Channel = draftPhone, draftPhone
	d.receiveClient(other)
	d.forward(false)

	m := privateReply("normal", "", "Paid this morning.")
	m.Channel, m.Sender, m.SenderAlt = "888@lid", "888@lid", clientPhoneJID
	d.receiveClient(m)
	d.receiveClient(m)
	d.forward(true)
	got := d.sender.sent[len(d.sender.sent)-1]
	if got.chat != draftGroup || len(got.mentions) != 1 || got.mentions[0] != draftAdmin ||
		!strings.Contains(got.text, m.Original) || d.sender.original.Original != remindPayment {
		t.Fatalf("plain text: %+v, parent %+v", got, d.sender.original)
	}
	d.forward(false)
	voice := privateReply("audio", "", "")
	voice.ClientAttachment = []byte("voice note")
	d.receiveClient(voice)
	d.forward(true)
	d.forward(true)
	if sent := d.sender.sent[len(d.sender.sent)-1]; sent.chat != draftGroup || sent.text != "voice note" {
		t.Fatalf("unquoted attachment: %+v", sent)
	}
	if _, err := d.DB.Exec("UPDATE client_deliveries SET sent_at=?", time.Now().Add(-25*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	d.receiveClient(privateReply("expired", "", "private"))
	d.forward(false)
	d.receiveClient(privateReply("exact", parent, "late but quoted"))
	d.forward(true)
	var count int
	if err := d.DB.QueryRow("SELECT COUNT(*) FROM inbox WHERE channel<>?", draftGroup).Scan(&count); err != nil || count != 0 {
		t.Fatalf("private inbox records: %d, %v", count, err)
	}
	if worked, err := d.process(ctx); err != nil || worked {
		t.Fatalf("unexpected command: %v %v", worked, err)
	}
}

func TestAmbiguousClientReplyStaysPrivateAndSilent(t *testing.T) {
	for _, otherGroup := range []bool{true, false} {
		d := newDraftTest(t)
		first := d.contactFrom(draftGroup, draftAdmin, askUpdate)
		if otherGroup {
			const chat = "222@g.us"
			addFoodPollTestGroup(t, d.Service, chat, "Accounts", true)
			d.contactFrom(chat, draftAdmin, remindPayment)
		} else {
			d.processMessage("222@lid", askUpdate, "")
			draft := d.reply(updateText)
			d.processMessage("222@lid", "yes", draft.id)
			d.dispatch(true)
			d.reply("Sent to Abdullah")
		}
		beforeIDs, beforeSends := d.sender.ids, len(d.sender.sent)
		d.receiveClient(privateReply("normal", "", "private"))
		receipt := privateReply("receipt", "", "")
		receipt.ClientAttachment = []byte("private attachment")
		d.receiveClient(receipt)
		d.receiveClient(privateReply("number", "", "1"))
		d.forward(false)
		if worked, err := d.process(t.Context()); err != nil || worked {
			t.Fatalf("ambiguous reply entered command handling: %v %v", worked, err)
		}
		if sent, err := d.sendReply(t.Context()); err != nil || sent || d.sender.ids != beforeIDs || len(d.sender.sent) != beforeSends {
			t.Fatalf("ambiguous reply triggered an outgoing message: %v %v", sent, err)
		}
		d.receiveClient(privateReply("explicit", first, "this one"))
		d.forward(true)
		if got := d.sender.sent[len(d.sender.sent)-1]; got.chat != draftGroup || !strings.HasSuffix(got.text, "this one") {
			t.Fatalf("quoted reply did not reach its original group: %+v", got)
		}
		if otherGroup {
			if err := d.SetApproval(t.Context(), "222@g.us", false); err != nil {
				t.Fatal(err)
			}
			d.receiveClient(privateReply("still ambiguous", "", "private"))
			d.forward(false)
		}
	}
}

type followupAI struct {
	*draftAI
	requests []ClientReplyRequest
	text     string
}

func (ai *followupAI) DraftClientReply(_ context.Context, request ClientReplyRequest) (string, error) {
	ai.requests = append(ai.requests, request)
	return ai.text, nil
}

func TestClientConversationDraftRequiresTaggedAdminConfirmation(t *testing.T) {
	d := newDraftTest(t)
	ctx := t.Context()
	ai := &followupAI{draftAI: d.ai, text: "Thanks for the update! Could you share the link when it's ready?"}
	d.AI = ai
	d.contactFrom(draftGroup, draftAdmin, askUpdate)
	m := privateReply("plain", "", "It should be ready tonight!")
	d.receiveClient(m)
	d.forward(true)
	notice := d.sender.sent[len(d.sender.sent)-1]
	if err := d.SaveClient(ctx, Client{Name: "Abdullah", Company: "Other", WhatsApp: "9876543211"}); err != nil {
		t.Fatal(err)
	}
	for _, sender := range []string{"222@lid", "333@lid"} {
		d.processMessage(sender, "send", notice.id)
		d.reply("Only the tagged admin")
	}
	addFoodPollTestGroup(t, d.Service, "222@g.us", "Accounts", true)
	d.receiveClient(Message{Channel: "222@g.us", Sender: draftAdmin, ID: "foreign", Body: "send", ReplyTo: notice.id, RequireBotReply: true, Time: time.Now()})
	if worked, err := d.process(ctx); err != nil || worked || len(ai.requests) != 0 {
		t.Fatalf("unauthorized follow-up: %v %v %+v", worked, err, ai.requests)
	}

	const instruction = "thank him and ask for the link"
	d.receiveClient(Message{Channel: draftGroup, Sender: draftPhone, ID: "followup", Original: instruction, Body: instruction,
		Time: time.Now(), ReplyTo: notice.id, RequireBotReply: true, BotQuote: "a group member " + notice.text,
		QuotedMessages: []QuotedMessage{{ID: notice.id, Text: notice.text, Assistant: true}}})
	if worked, err := d.process(ctx); err != nil || !worked {
		t.Fatalf("follow-up: %v %v", worked, err)
	}
	want := ClientReplyRequest{ClientName: "Abdullah", PreviousMessage: updateText, ClientReply: m.Original, Instruction: instruction}
	if len(ai.requests) != 1 || ai.requests[0] != want || ai.calls != 1 {
		t.Fatalf("writer saw %+v, initial calls %d", ai.requests, ai.calls)
	}
	d.dispatch(false)
	preview := d.reply(ai.text)
	if d.sender.original.ID != "followup" || !strings.Contains(preview.text, "Atlas Ltd") || strings.Contains(preview.text, "Other") || strings.Contains(preview.text, "Which client") {
		t.Fatalf("follow-up lost original client: %+v", preview)
	}
	var retained bool
	if err := d.DB.QueryRow(`SELECT EXISTS(SELECT 1 FROM inbox_client_forwards) OR EXISTS(SELECT 1 FROM message_reply_links WHERE parent_id=?)`, notice.id).Scan(&retained); err != nil || retained {
		t.Fatalf("quote retained: %v %v", retained, err)
	}
	d.processMessage("222@lid", "send", preview.id)
	d.reply("Only the person")
	d.dispatch(false)
	d.processMessage(draftAdmin, "send", preview.id)
	d.dispatch(true)
	sent := d.sender.sent[len(d.sender.sent)-1]
	if sent.chat != clientPhoneJID || sent.text != ai.text {
		t.Fatalf("wrong follow-up: %+v", sent)
	}
	d.reply("Sent to Abdullah")
	d.dispatch(false)
	// A redelivery of the first inbound message must not move to the new draft.
	d.receiveClient(m)
	d.forward(false)
	d.receiveClient(privateReply("again", "", "Sure, I'll send it tonight."))
	d.forward(true)
	again := d.sender.sent[len(d.sender.sent)-1]
	if again.chat != draftGroup || len(again.mentions) != 1 || again.mentions[0] != draftPhone || d.sender.original.ID != "followup" {
		t.Fatalf("reply after follow-up: %+v %+v", again, d.sender.original)
	}
	d.processMessage(draftAdmin, "yes", again.id)
	d.dispatch(false)
	cancel := d.reply(ai.text)
	d.processMessage(draftAdmin, "cancel", cancel.id)
	d.reply("Cancelled")
	d.dispatch(false)
}

func TestReplyToForwardedAttachmentAndClosedConversation(t *testing.T) {
	d := newDraftTest(t)
	ctx := t.Context()
	ai := &followupAI{draftAI: d.ai, text: "Thanks for sending this over!"}
	d.AI = ai
	id := d.contactFrom(draftGroup, draftAdmin, remindPayment)
	media := privateReply("photo", id, "")
	media.ClientAttachment = []byte("private receipt")
	d.receiveClient(media)
	d.forward(true)
	d.forward(true)
	attachment := d.sender.sent[len(d.sender.sent)-1]
	d.processMessage(draftAdmin, "thank him", attachment.id)
	if len(ai.requests) != 1 || ai.requests[0].PreviousMessage != paymentText || ai.requests[0].ClientReply != "" {
		t.Fatalf("attachment reply context: %+v", ai.requests)
	}
	d.reply(ai.text)
	ai.text = "[member 1]"
	d.processMessage(draftAdmin, "schedule a meeting", attachment.id)
	d.reply(clientReplyNeeded)
	if err := d.SaveClient(ctx, Client{ID: 1, Name: "Abdullah", Company: "Atlas Ltd", WhatsApp: "9876543212"}); err != nil {
		t.Fatal(err)
	}
	d.processMessage(draftAdmin, "ask about the payment", attachment.id)
	d.reply(clientChanged)
	if err := d.SetApproval(ctx, draftGroup, false); err != nil {
		t.Fatal(err)
	}
	if err := d.SetApproval(ctx, draftGroup, true); err != nil {
		t.Fatal(err)
	}
	d.processMessage(draftAdmin, "thank him", attachment.id)
	d.reply("conversation is closed")
	if len(ai.requests) != 2 {
		t.Fatalf("writer called on invalid route: %+v", ai.requests)
	}
	d.dispatch(false)
}
