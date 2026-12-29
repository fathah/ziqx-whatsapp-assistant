package group

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

const (
	draftGroup    = "111@g.us"
	draftAdmin    = "101@lid"
	draftPhone    = "919000000001@s.whatsapp.net"
	askUpdate     = "ask abdullah about project update"
	remindPayment = "remind abdullah about the payment tomorrow at 9am"
	updateText    = "Hi Abdullah! When you have a moment, could you let me know how the project is going?"
	paymentText   = "Hi Abdullah, just a gentle reminder about the payment. Thanks!"
)

type draftAI struct {
	Interpreter
	calls int
}

func (ai *draftAI) DraftClientMessage(_ context.Context, _ string, _ time.Time, scheduled bool) (ClientMessage, error) {
	ai.calls++
	if scheduled {
		return ClientMessage{Recipient: "Abdullah", Message: paymentText}, nil
	}
	return ClientMessage{Recipient: "Abdullah", Message: updateText}, nil
}

type draftSender struct {
	fakeSender
	original Message
	fail     bool
}

func (f *draftSender) SendReply(ctx context.Context, chat, id, text string, original Message, mentions ...string) error {
	f.original = original
	return f.Send(ctx, chat, id, text, mentions)
}

func (f *draftSender) Send(ctx context.Context, chat, id, text string, mentions []string) error {
	f.fakeSender.Send(ctx, chat, id, text, mentions)
	if f.fail {
		return fmt.Errorf("offline")
	}
	return nil
}

type draftTest struct {
	*Service
	t      *testing.T
	sender *draftSender
	ai     *draftAI
	seq    int
}

func newDraftTest(t *testing.T) *draftTest {
	t.Helper()
	s, _, _ := testService(t)
	s.Location = time.FixedZone("IST", 19800)
	d := &draftTest{Service: s, t: t, sender: &draftSender{}, ai: &draftAI{Interpreter: s.AI}}
	s.AI, s.Sender = d.ai, d.sender
	addFoodPollTestGroup(t, s, draftGroup, "Projects", true)
	if _, err := s.DB.Exec(`INSERT INTO people(jid,phone_jid,role) VALUES (?,?,'admin'),('222@lid',NULL,'admin')`, draftAdmin, draftPhone); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveClient(t.Context(), Client{Name: "Abdullah", Company: "Atlas Ltd", WhatsApp: "9876543210"}); err != nil {
		t.Fatal(err)
	}
	return d
}

func (d *draftTest) processMessage(from, text, parent string) {
	d.t.Helper()
	d.seq++
	ctx := d.t.Context()
	if err := d.Enqueue(ctx, Message{Channel: draftGroup, Sender: from, Body: text, Original: text, ID: fmt.Sprint(d.seq), Time: time.Now(), ReplyTo: parent, RequireBotReply: parent != ""}); err != nil {
		d.t.Fatal(err)
	}
	if worked, err := d.process(ctx); !worked || err != nil {
		d.t.Fatalf("process %q: %v (%v)", text, worked, err)
	}
}

func (d *draftTest) reply(want string) sentMessage {
	d.t.Helper()
	if sent, err := d.sendReply(d.t.Context()); !sent || err != nil {
		d.t.Fatalf("send %q: %v (%v)", want, sent, err)
	}
	m := d.sender.sent[len(d.sender.sent)-1]
	if m.chat != draftGroup || !strings.Contains(m.text, want) {
		d.t.Fatalf("reply %+v, wanted %q", m, want)
	}
	return m
}

func (d *draftTest) dispatch(want bool) {
	d.t.Helper()
	if worked, err := d.sendClientMessage(d.t.Context()); worked != want || err != nil {
		d.t.Fatalf("dispatch %v (%v), want %v", worked, err, want)
	}
}

func TestClientMessageRequiresOriginalAdminAndExactDraft(t *testing.T) {
	d := newDraftTest(t)
	d.processMessage("333@lid", askUpdate, "")
	d.reply(clientAdminOnly)
	if d.ai.calls != 0 {
		t.Fatal("normal user reached writer")
	}
	d.processMessage(draftAdmin, askUpdate, "")
	draft := d.reply(updateText)
	if d.sender.original.ID != "2" || d.sender.original.Sender != draftAdmin || d.sender.original.Original != askUpdate || strings.Contains(draft.text, "9876543210") {
		t.Fatalf("draft context: %+v %+v", d.sender.original, draft)
	}
	d.dispatch(false)
	d.processMessage("222@lid", "send", draft.id)
	d.reply("Only the person")
	d.processMessage(draftAdmin, "yes", "")
	d.reply("Yep")
	d.processMessage(draftAdmin, "send next week", draft.id)
	d.reply("original draft")
	d.dispatch(false)
	d.processMessage(draftPhone, "yes", draft.id)
	d.dispatch(true)
	got := d.sender.sent[len(d.sender.sent)-1]
	if got.chat != "919876543210@s.whatsapp.net" || got.text != updateText || d.ai.calls != 1 {
		t.Fatalf("wrong direct message: %+v, writer calls %d", got, d.ai.calls)
	}
	d.reply("Sent to Abdullah")
	d.processMessage(draftAdmin, "send", draft.id)
	d.reply("already been handled")
	d.dispatch(false)
}

func TestNumberedClientReplyFreezesChoices(t *testing.T) {
	d := newDraftTest(t)
	for i := 1; i <= 2; i++ {
		if err := d.SaveClient(t.Context(), Client{Name: fmt.Sprintf("Abdullah %d", i), WhatsApp: fmt.Sprintf("987654321%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	d.processMessage(draftAdmin, askUpdate, "")
	draft := d.reply("1. Abdullah 2")
	if !strings.Contains(draft.text, updateText) || !strings.Contains(draft.text, "2. Abdullah 1") || !strings.Contains(draft.text, "3. Abdullah · Atlas Ltd") {
		t.Fatal(draft.text)
	}
	for _, input := range []string{"yes", "0", "4", "1 please"} {
		d.processMessage(draftAdmin, input, draft.id)
		d.reply("listed number")
		d.dispatch(false)
	}
	if err := d.SaveClient(t.Context(), Client{Name: "Abdullah New", WhatsApp: "9876543213"}); err != nil {
		t.Fatal(err)
	}
	d.processMessage(draftAdmin, "1", draft.id)
	d.dispatch(true)
	got := d.sender.sent[len(d.sender.sent)-1]
	if got.chat != "919876543212@s.whatsapp.net" || got.text != updateText {
		t.Fatalf("wrong selection: %+v", got)
	}
	d.dispatch(false)
}

func TestClientReminderConfirmationAndDelivery(t *testing.T) {
	d := newDraftTest(t)
	ctx := t.Context()
	d.processMessage(draftAdmin, remindPayment, "")
	draft := d.reply(paymentText)
	tomorrow := time.Now().In(d.Location).AddDate(0, 0, 1)
	due := time.Date(tomorrow.Year(), tomorrow.Month(), tomorrow.Day(), 9, 0, 0, 0, d.Location).Unix()
	if !strings.Contains(draft.text, d.clientTime(due)) {
		t.Fatal(draft.text)
	}
	if entries, err := d.ClientReminders(ctx); err != nil || len(entries) != 0 {
		t.Fatalf("unconfirmed reminder: %+v %v", entries, err)
	}
	d.processMessage(draftAdmin, "schedule", draft.id)
	d.reply("Scheduled for Abdullah")
	if entries, err := d.ClientReminders(ctx); err != nil || len(entries) != 1 || entries[0] != (ClientReminder{"Abdullah", paymentText, due}) {
		t.Fatalf("scheduled reminder: %+v %v", entries, err)
	}
	d.dispatch(false)
	if _, err := d.DB.Exec("UPDATE client_drafts SET retry_at=0"); err != nil {
		t.Fatal(err)
	}
	d.dispatch(false)
	if _, err := d.DB.Exec("UPDATE client_drafts SET due_at=1"); err != nil {
		t.Fatal(err)
	}
	d.sender.fail = true
	d.dispatch(true)
	attempt := d.sender.sent[len(d.sender.sent)-1]
	d.sender.fail = false
	if _, err := d.DB.Exec("UPDATE client_drafts SET retry_at=0"); err != nil {
		t.Fatal(err)
	}
	d.dispatch(true)
	got := d.sender.sent[len(d.sender.sent)-1]
	if got.id != attempt.id || got.text != paymentText || got.chat != "919876543210@s.whatsapp.net" {
		t.Fatalf("direct reminder: %+v %+v", attempt, got)
	}
	d.dispatch(false)
	if entries, err := d.ClientReminders(ctx); err != nil || len(entries) != 0 {
		t.Fatalf("delivered reminder: %+v %v", entries, err)
	}
}

func TestClientDispatchGuards(t *testing.T) {
	for _, tc := range []string{"cancel", "role", "number", "group", "expired", "missing time", "unknown", "unverified number"} {
		t.Run(tc, func(t *testing.T) {
			d := newDraftTest(t)
			ctx := t.Context()
			switch tc {
			case "missing time":
				d.processMessage(draftAdmin, "remind Abdullah about payment", "")
				d.reply(clientTimeNeeded)
				return
			case "unknown":
				d.processMessage(draftAdmin, "ask Jack about payment", "")
				d.reply("couldn't find")
				return
			case "unverified number":
				if err := d.SaveClient(ctx, Client{ID: 1, Name: "Abdullah", WhatsApp: "987654321"}); err != nil {
					t.Fatal(err)
				}
				d.processMessage(draftAdmin, askUpdate, "")
				d.reply(clientNumberNeeded)
				return
			}
			d.processMessage(draftAdmin, remindPayment, "")
			draft := d.reply(paymentText)
			if tc == "expired" {
				if _, err := d.DB.Exec("UPDATE client_drafts SET expires_at=1"); err != nil {
					t.Fatal(err)
				}
				d.processMessage(draftAdmin, "yes", draft.id)
				d.reply("expired")
				d.dispatch(false)
				return
			}
			d.processMessage(draftAdmin, "yes", draft.id)
			d.reply("Scheduled")
			switch tc {
			case "cancel":
				d.processMessage(draftAdmin, "cancel", draft.id)
				d.reply("Cancelled")
			case "role":
				if err := d.UpdatePerson(ctx, draftAdmin, nil, new("user")); err != nil {
					t.Fatal(err)
				}
			case "number":
				if err := d.SaveClient(ctx, Client{ID: 1, Name: "Abdullah", WhatsApp: "9876543219"}); err != nil {
					t.Fatal(err)
				}
			case "group":
				for _, allowed := range []bool{false, true} {
					if err := d.SetApproval(ctx, draftGroup, allowed); err != nil {
						t.Fatal(err)
					}
				}
			}
			if _, err := d.DB.Exec("UPDATE client_drafts SET due_at=1,retry_at=1"); err != nil {
				t.Fatal(err)
			}
			before := len(d.sender.sent)
			d.dispatch(tc == "role" || tc == "number")
			if len(d.sender.sent) != before {
				t.Fatal("unexpected client message")
			}
		})
	}
}
