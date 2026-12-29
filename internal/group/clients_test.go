package group

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

type clientTestAI struct {
	Interpreter
	extract func(string) (Client, error)
}

func (a clientTestAI) ExtractClient(_ context.Context, body string) (Client, error) {
	return a.extract(body)
}

func TestAdminAddsClientsAcrossApprovedGroups(t *testing.T) {
	s, send, _ := testService(t)
	ctx := t.Context()
	const first, second, pending = "111@g.us", "222@g.us", "333@g.us"
	const lid, phone = "111@lid", "919000000001@s.whatsapp.net"
	const body = "hey add abdullah as client and link to ABC LLP his number is 987654321"
	addFoodPollTestGroup(t, s, first, "First", true)
	addFoodPollTestGroup(t, s, second, "Second", true)
	calls := 0
	var duringExtraction func()
	next := Client{Name: "abdullah", Company: "ABC LLP", WhatsApp: "987654321"}
	s.AI = clientTestAI{
		Interpreter: interpreterFunc(func(context.Context, string, ReplyContext, time.Time, string, []string, int) (Action, error) {
			return Action{Kind: AddClient}, nil
		}),
		extract: func(text string) (Client, error) {
			calls++
			if text != body {
				t.Fatalf("extraction used %q", text)
			}
			if duringExtraction != nil {
				duringExtraction()
			}
			return next, nil
		},
	}
	request := func(chat, from, alt, id, want string) {
		t.Helper()
		if err := s.Enqueue(ctx, Message{Channel: chat, Sender: from, SenderAlt: alt, Personal: chat == from,
			ID: id, Body: body, Original: body, Time: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if worked, err := s.process(ctx); err != nil || worked != (want != "") {
			t.Fatalf("process %s: %v %v", id, worked, err)
		}
		if want == "" {
			return
		}
		if sent, err := s.sendReply(ctx); err != nil || !sent {
			t.Fatalf("reply %s: %v %v", id, sent, err)
		}
		got := send.sent[len(send.sent)-1]
		if got.chat != chat || !strings.Contains(got.text, want) || strings.Contains(got.text, "987654321") {
			t.Fatalf("unexpected confirmation for %s: %+v", id, got)
		}
	}
	request(first, lid, phone, "normal", adminOnly)
	if err := s.UpdatePerson(ctx, phone, nil, new("admin")); err != nil {
		t.Fatal(err)
	}
	request(pending, lid, "", "pending", "")
	request(lid, lid, "", "private", "approved group")
	request(first, "222@lid", "", "other", adminOnly)
	if calls != 0 {
		t.Fatal("unauthorized message reached client extraction")
	}
	request(first, phone, "", "valid", "9 digits after +91")
	request(first, phone, "", "valid", "")
	request(second, lid, "", "duplicate", "didn't add another")
	clients, err := s.Clients(ctx)
	if err != nil || len(clients) != 1 || clients[0] != (Client{ID: 1, Name: "abdullah", Company: "ABC LLP", WhatsApp: "+91987654321"}) {
		t.Fatalf("client from WhatsApp: %+v (%v)", clients, err)
	}

	next = Client{Name: "Alex", Company: "Example Ltd", WhatsApp: "+1 202 555 0123", Website: "example.com", Project: "Mobile App"}
	request(second, lid, "", "second", "Added Alex")
	next.WhatsApp = "9876543210"
	duringExtraction = func() {
		if err := s.UpdatePerson(ctx, lid, nil, new("user")); err != nil {
			t.Fatal(err)
		}
	}
	request(first, phone, "", "revoked", adminOnly)
	clients, err = s.Clients(ctx)
	if err != nil || len(clients) != 2 || clients[0].Project != "Mobile App" || clients[0].Website != "example.com" || clients[0].WhatsApp != "+12025550123" {
		t.Fatalf("clients after role revocation: %+v (%v)", clients, err)
	}
	if tasks, err := s.TaskList(ctx); err != nil || len(tasks) != 0 {
		t.Fatalf("unexpected tasks: %+v (%v)", tasks, err)
	}
}

func TestClientValidationAndUpdates(t *testing.T) {
	s, _, _ := testService(t)
	ctx := t.Context()
	c := Client{Name: "  Asha  Rao ", WhatsApp: "098765 43210"}
	if err := s.SaveClient(ctx, c); err != nil {
		t.Fatal(err)
	}
	for _, number := range []string{"+91 98765-43210", "919876543210", "0091 9876543210"} {
		if err := s.SaveClient(ctx, Client{Name: "Another", WhatsApp: number}); !errors.Is(err, ErrClientExists) {
			t.Fatalf("duplicate %s: %v", number, err)
		}
	}
	for invalid, want := range map[Client]error{
		{}:                               ErrClientName,
		{Name: "Test", WhatsApp: "1234"}: ErrClientPhone,
		{Name: "Test", Website: "javascript:alert(1)"}:    ErrClientWebsite,
		{Name: "Test", Project: strings.Repeat("a", 241)}: ErrClientDetails,
		{ID: 99, Name: "Unknown"}:                         ErrUnknownClient,
	} {
		if err := s.SaveClient(ctx, invalid); !errors.Is(err, want) {
			t.Fatalf("invalid client %+v: %v, want %v", invalid, err, want)
		}
	}
	c.ID, c.Project = 1, "Website"
	if err := s.SaveClient(ctx, c); err != nil {
		t.Fatal(err)
	}
	clients, err := s.Clients(ctx)
	if err != nil || len(clients) != 1 || clients[0] != (Client{ID: 1, Name: "Asha Rao", WhatsApp: "+919876543210", Project: "Website"}) || clients[0].CheckNumber() {
		t.Fatalf("updated client: %+v (%v)", clients, err)
	}
}
