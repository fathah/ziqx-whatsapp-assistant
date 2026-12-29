package group

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ziqx/whatsapp-assistant/internal/sqlite"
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
	if err := s.UpdatePerson(ctx, phone, nil, new("admin")); err != nil {
		t.Fatal(err)
	}
	request(Message{Channel: lid, Sender: lid, SenderAlt: phone, ID: "fathah", Body: "call me as Fathah", Personal: true},
		"I’ll call you Fathah")
	request(Message{Channel: chat, Sender: author, ID: "first", Body: "/task add Send invoice", Mentions: []string{phone}},
		"📋 Task #2 · Send invoice\n👤 Assigned to Fathah\n🚩 Priority P4")
	request(Message{Channel: chat, Sender: phone, ID: "boss", Body: "update my as Boss"}, "I’ll call you Boss")
	request(Message{Channel: chat, Sender: lid, ID: "hello", Body: "hello"}, "Hey Boss")

	people, err := s.People(ctx)
	if err != nil || len(people) != 2 || people[0] != (Person{JID: lid, PhoneJID: phone, Name: "Boss", Role: "admin"}) || people[1].Role != "user" {
		t.Fatalf("unexpected people: %+v (%v)", people, err)
	}
	if err := s.UpdatePerson(ctx, phone, new("Fathah K"), nil); err != nil {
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

func TestPersonRoleMigrationAndMerge(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "assistant.db")
	oldSchema := strings.Replace(Schema, personRoleColumn+",", "", 1)
	oldSchema = strings.Replace(oldSchema, personRoleUpdatedColumn+",", "", 1)
	oldDB, err := sqlite.Open(ctx, path, oldSchema)
	if err != nil {
		t.Fatal(err)
	}
	const lid, phone = "222@lid", "91900000222@s.whatsapp.net"
	_, err = oldDB.ExecContext(ctx, `INSERT INTO people (jid, name, named_at) VALUES (?, 'Ada', 1), (?, '', 0)`, lid, phone)
	oldDB.Close()
	if err != nil {
		t.Fatal(err)
	}
	db, err := OpenDatabase(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := &Service{DB: db}
	if people, err := s.People(ctx); err != nil || len(people) != 2 || people[0].Name != "Ada" || people[0].Role != "user" || people[1].Role != "user" {
		t.Fatalf("legacy people after upgrade: %+v (%v)", people, err)
	}
	if err := s.UpdatePerson(ctx, "123@lid", nil, new("admin")); !errors.Is(err, ErrUnknownPerson) {
		t.Fatalf("updating unknown person: %v", err)
	}
	if err := s.UpdatePerson(ctx, lid, nil, new("admin")); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdatePerson(ctx, phone, nil, new("admin")); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdatePerson(ctx, phone, nil, new("user")); err != nil {
		t.Fatal(err)
	}
	// Re-saving a name with the previous role must not supersede the newer demotion.
	if err := s.UpdatePerson(ctx, lid, new("Ada K"), new("admin")); err != nil {
		t.Fatal(err)
	}
	if err := s.Enqueue(ctx, Message{Channel: lid, Sender: lid, SenderAlt: phone, Personal: true, ID: "link", Time: time.Now()}); err != nil {
		t.Fatal(err)
	}
	people, err := s.People(ctx)
	if err != nil || len(people) != 1 || people[0] != (Person{JID: lid, PhoneJID: phone, Name: "Ada K", Role: "user"}) {
		t.Fatalf("latest role and name after merge: %+v (%v)", people, err)
	}
	if err := s.UpdatePerson(ctx, phone, nil, new("admin")); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s.DB, err = OpenDatabase(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.DB.Close()
	if people, err := s.People(ctx); err != nil || len(people) != 1 || people[0].Role != "admin" || people[0].Name != "Ada K" {
		t.Fatalf("role changed via phone after restart: %+v (%v)", people, err)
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
