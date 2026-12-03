package group

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestPreferredNamesFollowWhatsAppIdentity(t *testing.T) {
	s, sender, _ := testService(t)
	ctx := t.Context()
	const chat, author, lid, phone = "123@g.us", "111@lid", "222@lid", "91900000222@s.whatsapp.net"
	addFoodPollTestGroup(t, s, chat, "Crew", true)
	s.AI = nil
	request := func(m Message, expected string) {
		t.Helper()
		m.Time = time.Now()
		if err := s.Enqueue(ctx, m); err != nil {
			t.Fatal(err)
		}
		if worked, err := s.process(ctx); err != nil || !worked {
			t.Fatalf("process %q: %v, %v", m.Body, worked, err)
		}
		if sent, err := s.sendReply(ctx); err != nil || !sent || !strings.Contains(sender.sent[len(sender.sent)-1].text, expected) {
			t.Fatalf("reply to %q: %+v, %v", m.Body, sender.sent, err)
		}
	}
	request(Message{Channel: chat, Sender: author, ID: "tag", Body: "/task add Check inventory", Mentions: []string{phone}},
		"👤 Assigned to the tagged folks")
	request(Message{Channel: lid, Sender: lid, SenderAlt: phone, ID: "fathah", Body: "call me as Fathah", Personal: true},
		"I’ll call you Fathah")
	request(Message{Channel: chat, Sender: author, ID: "first", Body: "/task add Send invoice", Mentions: []string{phone}},
		"📋 Task #2 · Send invoice\n👤 Assigned to Fathah\n🚩 Priority P4")
	request(Message{Channel: chat, Sender: phone, ID: "boss", Body: "update my as Boss"}, "I’ll call you Boss")
	request(Message{Channel: chat, Sender: lid, ID: "hello", Body: "hello"}, "Hey Boss")

	people, err := s.People(ctx)
	if err != nil || len(people) != 2 || people[0] != (Person{JID: lid, PhoneJID: phone, Name: "Boss"}) {
		t.Fatalf("unexpected people: %+v (%v)", people, err)
	}
	if err := s.SetPersonName(ctx, phone, "Fathah K", time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	request(Message{Channel: chat, Sender: author, ID: "reassign", Body: "change task #2 to [member 1]", Mentions: []string{lid}},
		"task #2 is for Fathah K now")
	if _, err := s.DB.ExecContext(ctx, `UPDATE reminders SET retry_at=? WHERE channel=? AND task_id=2`, time.Now().Unix(), chat); err != nil {
		t.Fatal(err)
	}
	if err := s.Reminders(ctx); err != nil {
		t.Fatal(err)
	}
	reminder := sender.sent[len(sender.sent)-1]
	if !strings.Contains(reminder.text, "Hey Fathah K") || len(reminder.mentions) != 1 || reminder.mentions[0] != lid {
		t.Fatalf("name or native tag missing from reminder: %+v", reminder)
	}
}

func TestPreferredNameWording(t *testing.T) {
	for _, body := range []string{
		"update my as Fathah",
		"update my name to Fathah",
		"please change my name to Fathah",
		"set my preferred name as Fathah",
		"CALL ME AS Fathah",
	} {
		if name, ok := requestedName(body); !ok || name != "Fathah" {
			t.Errorf("requestedName(%q) = %q, %v", body, name, ok)
		}
	}
	for _, body := range []string{"update my task as Fathah", "set my reminder to tomorrow", "call me at 1pm"} {
		if IsNameRequest(body) {
			t.Errorf("%q was interpreted as a name request", body)
		}
	}
}

func TestAdminMemoryAndKnowledgeScopes(t *testing.T) {
	s, _, _ := testService(t)
	ctx := t.Context()
	const first, second, sender, phone, other = "111@g.us", "222@g.us", "111@lid", "91900000111@s.whatsapp.net", "222@lid"
	addFoodPollTestGroup(t, s, first, "Projects", true)
	addFoodPollTestGroup(t, s, second, "Crew", true)
	send := func(channel, from, alt, id, body string, personal bool) {
		t.Helper()
		if err := s.Enqueue(ctx, Message{Channel: channel, Sender: from, SenderAlt: alt, ID: id, Time: time.Now(),
			Body: body, Original: body, Personal: personal}); err != nil {
			t.Fatal(err)
		}
		if worked, err := s.process(ctx); err != nil || !worked {
			t.Fatalf("process %s: %v (%v)", id, worked, err)
		}
	}
	send(first, sender, phone, "old", "old group memory", false)
	send(second, phone, "", "other-group", "another group memory", false)
	send(sender, sender, "", "private", "private memory", true)
	send(first, other, "", "other-sender", "other member memory", false)
	entries, err := s.MemoryEntries(ctx, MemoryFilter{Person: phone})
	if err != nil || len(entries) != 3 {
		t.Fatalf("individual memory: %+v (%v)", entries, err)
	}
	entries, err = s.MemoryEntries(ctx, MemoryFilter{Chat: first, Person: sender, Search: "OLD"})
	if err != nil || len(entries) != 1 || entries[0].Text != "old group memory" {
		t.Fatalf("filtered memory: %+v (%v)", entries, err)
	}
	if err := s.SetMemoryEntry(ctx, entries[0].ID, "updated spec"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetKnowledgeNotes(ctx, "group", first, "Group project notes"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetKnowledgeNotes(ctx, "contact", phone, "Contact preferences"); err != nil {
		t.Fatal(err)
	}
	want := []Knowledge{{"Group project notes", "Contact preferences", "group"},
		{Group: "Group project notes", ChatScope: "group"}, {Contact: "Contact preferences", ChatScope: "private"}, {}}
	s.AI = interpreterFunc(func(ctx context.Context, _ string, _ ReplyContext, _ time.Time, _ string, history []string, _ int) (Action, error) {
		if got := KnowledgeFromContext(ctx); got != want[0] {
			t.Fatalf("context: %+v, want %+v", got, want[0])
		}
		if want[0].Group != "" && !strings.Contains(strings.Join(history, "\n"), "updated spec") {
			t.Fatalf("updated memory missing from same-chat context: %v", history)
		}
		if want[0].Group == "" && strings.Contains(strings.Join(history, "\n"), "updated spec") {
			t.Fatalf("memory crossed chats: %v", history)
		}
		want = want[1:]
		return Action{}, ErrNoAction
	})
	send(first, phone, "", "context-one", "What do we know?", false)
	send(first, other, "", "context-two", "What do we know?", false)
	send(sender, sender, "", "context-three", "What do we know?", true)
	send(second, other, "", "context-four", "What do we know?", false)
	if len(want) != 0 {
		t.Fatalf("missing model requests: %v", want)
	}
}
