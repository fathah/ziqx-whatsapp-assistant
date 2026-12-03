package group

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestCompleteNumberedTasksInOneMessage(t *testing.T) {
	s, sender, _ := testService(t)
	s.AI = nil
	ctx := t.Context()
	const chat, other = "111@g.us", "222@g.us"
	for _, channel := range []string{chat, other} {
		if err := s.ObserveGroup(ctx, channel, channel, true); err != nil {
			t.Fatal(err)
		}
		if err := s.SetApproval(ctx, channel, true); err != nil {
			t.Fatal(err)
		}
	}
	request := func(channel, id, body string) string {
		t.Helper()
		if err := s.Enqueue(ctx, Message{Channel: channel, ID: id, Sender: "555@lid", Body: body, Time: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if processed, err := s.process(ctx); !processed || err != nil {
			t.Fatalf("process %q: %v, %v", body, processed, err)
		}
		if sent, err := s.sendReply(ctx); !sent || err != nil {
			t.Fatalf("send reply: %v, %v", sent, err)
		}
		return sender.sent[len(sender.sent)-1].text
	}
	due := time.Now().UTC().Add(time.Hour).Format("2006-01-02 15:04")
	for i := 1; i <= 4; i++ {
		request(chat, fmt.Sprint(i), fmt.Sprintf("/task add Item %d | %s", i, due))
	}
	request(other, "other", "/task add Another group's task | "+due)
	if got := request(chat, "batch", "mark #1 #2 #3 as done"); got != "Nice, marked #1 done.\nNice, marked #2 done.\nNice, marked #3 done." {
		t.Fatalf("batch reply = %q", got)
	}
	if got := request(chat, "mixed", "Please complete tasks #2, #4, #4, and #99."); got != "No open task #2 in this group.\nNice, marked #4 done.\nNo open task #99 in this group." {
		t.Fatalf("mixed reply = %q", got)
	}
	for channel, wantOpen := range map[string]int{chat: 0, other: 1} {
		var open, pending int
		err := s.DB.QueryRowContext(ctx, `SELECT
			(SELECT COUNT(*) FROM tasks WHERE channel=? AND completed_at IS NULL),
			(SELECT COUNT(*) FROM reminders WHERE channel=? AND retry_at IS NOT NULL)`, channel, channel).Scan(&open, &pending)
		if err != nil || open != wantOpen || pending != wantOpen {
			t.Fatalf("channel %s: %d open tasks, %d pending reminders, error %v", channel, open, pending, err)
		}
	}
}

func TestTaskCompletionShortcuts(t *testing.T) {
	s, sender, model := testService(t)
	ctx := t.Context()
	const chat, other = "111@g.us", "222@g.us"
	const firstAssignee, newAssignee, alternate = "333@lid", "444@lid", "919000000004@s.whatsapp.net"
	for _, channel := range []string{chat, other} {
		if err := s.ObserveGroup(ctx, channel, channel, true); err != nil {
			t.Fatal(err)
		}
		if err := s.SetApproval(ctx, channel, true); err != nil {
			t.Fatal(err)
		}
	}
	process := func() {
		t.Helper()
		if more, err := s.process(ctx); !more || err != nil {
			t.Fatalf("process: %v, %v", more, err)
		}
	}
	command := func(eventID, body, assignee string) sentMessage {
		t.Helper()
		if err := s.Enqueue(ctx, Message{Channel: chat, Sender: "555@lid", ID: eventID, Body: body,
			Mentions: []string{assignee}, Time: time.Now()}); err != nil {
			t.Fatal(err)
		}
		process()
		if sent, err := s.sendReply(ctx); !sent || err != nil {
			t.Fatalf("send reply: %v, %v", sent, err)
		}
		return sender.sent[len(sender.sent)-1]
	}
	complete := func(channel, eventID, target, from, alt string, reaction bool, queued bool) {
		t.Helper()
		if _, err := s.EnqueueTaskCompletion(ctx, TaskCompletion{Channel: channel, ID: eventID, TargetID: target,
			Sender: from, SenderAlt: alt, Reaction: reaction, Time: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if more, err := s.process(ctx); more != queued || err != nil {
			t.Fatalf("process %s: %v, %v", eventID, more, err)
		}
	}
	assertCompletion := func(id int64, want bool) {
		t.Helper()
		var completed, nextReminder sql.NullInt64
		err := s.DB.QueryRowContext(ctx, `SELECT t.completed_at, r.retry_at FROM tasks t JOIN reminders r
			ON r.channel=t.channel AND r.task_id=t.id WHERE t.channel=? AND t.id=?`, chat, id).Scan(&completed, &nextReminder)
		if err != nil || completed.Valid != want || (want && nextReminder.Valid) {
			t.Fatalf("task #%d completed=%v retry=%v err=%v", id, completed, nextReminder, err)
		}
	}
	create := func(task int64) sentMessage {
		return command(fmt.Sprintf("new-%d", task), "/task add Buy milk | "+time.Now().UTC().Add(time.Hour).Format("2006-01-02 15:04"), firstAssignee)
	}
	confirmation := create(1)
	complete(other, "cross-group", confirmation.id, firstAssignee, "", false, false)
	complete(chat, "wrong-target", "unrelated-message", firstAssignee, "", false, false)
	complete(chat, "reaction-on-confirmation", confirmation.id, firstAssignee, "", true, false)
	command("new-assignee", "change task #1 to [member 1]", newAssignee)
	complete(chat, "old-assignee", confirmation.id, firstAssignee, "", false, true)
	assertCompletion(1, false)
	complete(chat, "quoted-done", confirmation.id, alternate, newAssignee, false, true)
	complete(chat, "quoted-done", confirmation.id, alternate, newAssignee, false, false)
	complete(chat, "done-again", confirmation.id, newAssignee, "", false, true)
	assertCompletion(1, true)
	if sent, err := s.sendReply(ctx); !sent || err != nil || sender.sent[len(sender.sent)-1].text != "Nice, marked #1 done." {
		t.Fatalf("completion reply failed: %v, %v, %+v", sent, err, sender.sent)
	}
	if sent, err := s.sendReply(ctx); sent || err != nil {
		t.Fatalf("extra completion reply: %v, %v", sent, err)
	}

	for _, useLegacyReminder := range []bool{false, true} {
		taskID := int64(2)
		if useLegacyReminder {
			taskID = 3
		}
		create(taskID)
		if _, err := s.DB.ExecContext(ctx, `UPDATE reminders SET retry_at=1 WHERE channel=? AND task_id=?`, chat, taskID); err != nil {
			t.Fatal(err)
		}
		if err := s.Reminders(ctx); err != nil {
			t.Fatal(err)
		}
		reminderID := sender.sent[len(sender.sent)-1].id
		if useLegacyReminder {
			if _, err := s.DB.ExecContext(ctx, `UPDATE reminders SET message_id=?, due_at=sent_at, retry_at=NULL WHERE channel=? AND task_id=?`, reminderID, chat, taskID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.DB.ExecContext(ctx, `DELETE FROM task_messages WHERE channel=? AND message_id=?`, chat, reminderID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.DB.ExecContext(ctx, taskCompletionSchema); err != nil {
				t.Fatal(err)
			}
		}
		complete(chat, fmt.Sprintf("non-assignee-%d", taskID), reminderID, newAssignee, "", true, true)
		assertCompletion(taskID, false)
		complete(chat, fmt.Sprintf("checked-%d", taskID), reminderID, firstAssignee, "", true, true)
		assertCompletion(taskID, true)
		if sent, err := s.sendReply(ctx); !sent || err != nil || sender.sent[len(sender.sent)-1].text != fmt.Sprintf("Nice, marked #%d done.", taskID) {
			t.Fatalf("reaction confirmation failed: %v, %v, %+v", sent, err, sender.sent)
		}
	}
	for _, shortcut := range []struct {
		id       int64
		name     string
		reaction bool
	}{
		{4, "everyone-quoted-done", false},
		{5, "everyone-checked", true},
	} {
		create(shortcut.id)
		command("reassign-"+shortcut.name, fmt.Sprintf("reassign task #%d to everyone", shortcut.id), "")
		if _, err := s.DB.ExecContext(ctx, `UPDATE reminders SET sent_at=?, retry_at=1 WHERE channel=? AND task_id=?`,
			time.Now().Add(-time.Hour).Unix(), chat, shortcut.id); err != nil {
			t.Fatal(err)
		}
		if err := s.Reminders(ctx); err != nil {
			t.Fatal(err)
		}
		reminder := sender.sent[len(sender.sent)-1]
		if !strings.HasPrefix(reminder.text, "Hey everyone, is this done yet?") {
			t.Fatalf("expected a group reminder, got %q", reminder.text)
		}
		complete(chat, shortcut.name, reminder.id, "777@lid", "", shortcut.reaction, true)
		assertCompletion(shortcut.id, true)
		want := fmt.Sprintf("Nice, marked #%d done.", shortcut.id)
		if sent, err := s.sendReply(ctx); !sent || err != nil || sender.sent[len(sender.sent)-1].text != want {
			t.Fatalf("everyone completion reply failed: %v, %v, %+v", sent, err, sender.sent)
		}
	}
	if len(model.sentHistory) != 0 {
		t.Fatal("a task completion shortcut went through AI")
	}
}
