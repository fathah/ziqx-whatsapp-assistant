package group

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

func (d *draftTest) history(manual bool) []ClientHistoryEntry {
	d.t.Helper()
	entries, err := d.ClientHistory(d.t.Context(), 1, 0, manual)
	if err != nil {
		d.t.Fatal(err)
	}
	return entries
}

func TestClientHistoryTracksActualSendsAndRelays(t *testing.T) {
	d := newDraftTest(t)
	ctx := t.Context()
	d.processMessage(draftAdmin, askUpdate, "")
	preview := d.reply(updateText)
	d.processMessage(draftAdmin, "send", preview.id)
	if rows := d.history(false); len(rows) != 0 {
		t.Fatalf("unsent draft is visible: %+v", rows)
	}
	d.dispatch(true)
	out := d.sender.sent[len(d.sender.sent)-1]
	d.reply("Sent to Abdullah")
	echo := privateReply(out.id, "", updateText)
	echo.FromMe = true
	d.receiveClient(echo)
	photo := privateReply("proof", out.id, "Here is the progress")
	photo.ClientMedia = "Photo"
	photo.ClientAttachment = []byte("image")
	d.receiveClient(photo)
	d.receiveClient(photo)
	rows := d.history(false)
	if len(rows) != 2 || rows[1].Status != "sent" || rows[1].Text != updateText || rows[1].Group != "Projects" ||
		rows[0].Status != "pending" || rows[0].Media != "Photo" || rows[0].Text != photo.Original {
		t.Fatalf("pending: %+v", rows)
	}
	d.forward(true)
	if got := d.history(false)[0].Status; got != "pending" {
		t.Fatalf("media still pending: %s", got)
	}
	d.forward(true)
	if got := d.history(false)[0]; got.Status != "forwarded" || got.Text != photo.Original || got.Group != "Projects" {
		t.Fatalf("forwarded: %+v", got)
	}
	if err := d.SetClientReplyHandled(ctx, 1, rows[0].ID, true); !errors.Is(err, ErrUnknownClientReply) {
		t.Fatalf("updated automatic reply: %v", err)
	}
	d.receiveClient(privateReply("pending", out.id, "Needs follow-up"))
	if err := d.SetApproval(ctx, draftGroup, false); err != nil {
		t.Fatal(err)
	}
	if got := d.history(true); len(got) != 1 || got[0].Text != "Needs follow-up" {
		t.Fatalf("revoked route: %+v", got)
	}
}

func TestClientHistoryManualReviewAndIsolation(t *testing.T) {
	d := newDraftTest(t)
	ctx := t.Context()
	addFoodPollTestGroup(t, d.Service, "222@g.us", "Sales", true)
	d.contactFrom(draftGroup, draftAdmin, askUpdate)
	d.contactFrom("222@g.us", "222@lid", remindPayment)
	m := privateReply("ambiguous", "", "Will check by Friday")
	m.Sender, m.Channel, m.SenderAlt = "72@lid", "72@lid", clientPhoneJID
	d.receiveClient(m)
	d.receiveClient(m)
	d.forward(false)
	manual := d.history(true)
	if len(manual) != 1 || manual[0].Status != "manual" || manual[0].Group != "" || manual[0].Text != m.Original {
		t.Fatalf("manual: %+v", manual)
	}
	clients, err := d.Clients(ctx)
	if err != nil || clients[0].ManualCount != 1 {
		t.Fatalf("counts: %+v %v", clients, err)
	}
	id := manual[0].ID
	if err := d.SetClientReplyHandled(ctx, 2, id, true); !errors.Is(err, ErrUnknownClientReply) {
		t.Fatalf("cross-client edit: %v", err)
	}
	if err := d.SetClientReplyHandled(ctx, 1, id, true); err != nil {
		t.Fatal(err)
	}
	if len(d.history(true)) != 0 || d.history(false)[0].Status != "handled" {
		t.Fatal("review status not saved")
	}
	if err := d.SetClientReplyHandled(ctx, 1, id, false); err != nil {
		t.Fatal(err)
	}
	if len(d.history(true)) != 1 {
		t.Fatal("reopen failed")
	}

	manualSend := privateReply("handwritten", "", "Thanks for letting us know!")
	manualSend.FromMe = true
	manualSend.Sender = draftPhone
	d.receiveClient(manualSend)
	if got := d.history(false); len(got) != 4 || got[0].Status != "sent" || got[0].Text != manualSend.Original {
		t.Fatalf("linked device: %+v", got)
	}
	if err := d.SaveClient(ctx, Client{ID: 1, Name: "Abdullah", WhatsApp: "9876543211"}); err != nil {
		t.Fatal(err)
	}
	if err := d.SaveClient(ctx, Client{Name: "Another client", WhatsApp: "9876543210"}); err != nil {
		t.Fatal(err)
	}
	if other, err := d.ClientHistory(ctx, 2, 0, false); err != nil || len(other) != 0 {
		t.Fatalf("history changed owners: %+v %v", other, err)
	}
	if rows := d.history(false); len(rows) != 4 {
		t.Fatalf("lost history: %+v", rows)
	}
}

func TestClientHistoryOrderingAndPagination(t *testing.T) {
	d := newDraftTest(t)
	ctx := t.Context()
	now := time.Now()
	for i := 0; i < ClientHistoryPageSize+2; i++ {
		m := privateReply(fmt.Sprint(i), "", fmt.Sprint(i))
		m.Time = now
		d.receiveClient(m)
	}
	d.receiveClient(privateReply("other", "manual-send", "A reply to a manual message"))
	first := d.history(true)
	if len(first) != ClientHistoryPageSize+1 || first[0].Text != "A reply to a manual message" {
		t.Fatalf("first page: %+v", first)
	}
	second, err := d.ClientHistory(ctx, 1, first[ClientHistoryPageSize-1].ID, true)
	if err != nil || len(second) != 3 || second[0].ID != first[ClientHistoryPageSize].ID || second[2].Text != "0" {
		t.Fatalf("second page: %+v %v", second, err)
	}
}

func TestClientHistoryMigratesExistingSendsOnce(t *testing.T) {
	d := newDraftTest(t)
	d.contactFrom(draftGroup, draftAdmin, remindPayment)
	if _, err := d.DB.Exec(`DELETE FROM client_history; DELETE FROM settings WHERE name='client_history_backfilled'`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := d.DB.Exec(clientHistorySchema); err != nil {
			t.Fatal(err)
		}
	}
	if rows := d.history(false); len(rows) != 1 || rows[0].Text != paymentText || rows[0].Status != "sent" || rows[0].At <= 0 {
		t.Fatalf("backfilled sends: %+v", rows)
	}
}

func TestClientDirectCommandsAndResponsesStayOutOfManualReview(t *testing.T) {
	d := newDraftTest(t)
	ctx := t.Context()
	in := privateReply("greeting", "", "@ziqxy hi")
	in.RequireBotReply = false
	in.Body = "hi"
	d.receiveClient(in)
	if worked, err := d.process(ctx); err != nil || !worked {
		t.Fatalf("command: %v %v", worked, err)
	}
	if sent, err := d.sendReply(ctx); err != nil || !sent {
		t.Fatalf("response: %v %v", sent, err)
	}
	response := d.sender.sent[len(d.sender.sent)-1]
	rows := d.history(false)
	if response.chat != clientPhoneJID || len(rows) != 2 || rows[0].Status != "sent" || rows[0].Text != response.text ||
		rows[1].Status != "received" || rows[1].Text != in.Original {
		t.Fatalf("direct exchange: %+v %+v", response, rows)
	}
	d.receiveClient(privateReply("again", response.id, "hello"))
	if got := d.history(true); len(got) != 0 {
		t.Fatalf("direct chat flagged: %+v", got)
	}
}
