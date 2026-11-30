package group

import (
	"database/sql"
	"fmt"
	"testing"
	"time"
)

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
	if len(model.sentHistory) != 0 {
		t.Fatal("a task completion shortcut went through AI")
	}
}
