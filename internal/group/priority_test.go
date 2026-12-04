package group

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ziqx/whatsapp-assistant/internal/sqlite"
)

type priorityClassifier struct {
	Interpreter
	priority int
}

func (p priorityClassifier) ClassifyTaskPriority(context.Context, string, ReplyContext, time.Time) (int, error) {
	return p.priority, nil
}

func TestCreateTaskWithExplicitPriority(t *testing.T) {
	tomorrow := time.Now().UTC().AddDate(0, 0, 1)
	due := time.Date(tomorrow.Year(), tomorrow.Month(), tomorrow.Day(), 9, 0, 0, 0, time.UTC)
	scheduled := due.Format("2006-01-02 15:04")
	for _, tc := range []struct {
		name, body, aiText string
		aiKind             Kind
		priority           int
		reminder           bool
	}{
		{"explicit override", "add a P1 task to pay the bill tomorrow at 9am", "add a task to pay the bill tomorrow at 9am", CreateReminder, 1, true},
		{"recorded as a task", "Please create a p3 task to pay the bill tomorrow at 9am", "Please create a task to pay the bill tomorrow at 9am", OneTimeReminder, 3, true},
		{"typed in slash command", "/task add Pay the bill | p2", "", "", 2, false},
		{"slash command with time", "/task add Pay the bill | " + scheduled + " | P4", "", "", 4, true},
		{"invalid natural language priority", "add a P6 task to pay the bill tomorrow at 9am", "", "", 0, false},
		{"invalid slash command priority", "/task add Pay the bill | P0", "", "", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, sender, _ := testService(t)
			ctx := t.Context()
			const chat = "111@g.us"
			addFoodPollTestGroup(t, s, chat, "Crew", true)
			s.AI = interpreterFunc(func(_ context.Context, text string, _ ReplyContext, _ time.Time, _ string, _ []string, _ int) (Action, error) {
				if tc.aiText == "" || text != tc.aiText {
					t.Fatalf("unexpected request to AI: %q", text)
				}
				return Action{Kind: tc.aiKind, Title: "Pay the bill", RemindAt: scheduled, Priority: 5}, nil
			})
			if err := s.Enqueue(ctx, Message{Channel: chat, Sender: "111@lid", ID: "request", Body: tc.body, Time: time.Now()}); err != nil {
				t.Fatal(err)
			}
			if more, err := s.process(ctx); err != nil || !more {
				t.Fatalf("process: %v (%v)", more, err)
			}
			if sent, err := s.sendReply(ctx); err != nil || !sent || len(sender.sent) != 1 {
				t.Fatalf("send reply: %v (%v)", sent, err)
			}
			tasks, err := s.TaskList(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if tc.priority == 0 {
				if len(tasks) != 0 || sender.sent[0].text != errInvalidTaskPriority.Error() {
					t.Fatalf("invalid priority: tasks %+v, reply %q", tasks, sender.sent[0].text)
				}
				return
			}
			want := fmt.Sprintf("📋 Task #1 · Pay the bill\n👤 Assigned to everyone\n🚩 Priority P%d", tc.priority)
			if tc.reminder {
				want += "\n⏰ Reminder " + due.Format("2006-01-02 15:04 MST")
			}
			if len(tasks) != 1 || tasks[0].Title != "Pay the bill" || tasks[0].Priority != tc.priority || tasks[0].RemindAt.Valid != tc.reminder ||
				tc.reminder && tasks[0].RemindAt.Int64 != due.Unix() || sender.sent[0].text != want {
				t.Fatalf("created task: %+v, reply %q", tasks, sender.sent[0].text)
			}
		})
	}
}

func TestTaskReminderFollowUps(t *testing.T) {
	for priority, hours := range []int{1, 6, 12, 24, 24} {
		priority++
		t.Run(fmt.Sprintf("P%d", priority), func(t *testing.T) {
			s, sender, _ := testService(t)
			s.AI = priorityClassifier{priority: priority}
			ctx := t.Context()
			const chat, creator, original, current = "111@g.us", "111@lid", "222@lid", "333@lid"
			addFoodPollTestGroup(t, s, chat, "Crew", true)
			process := func() {
				t.Helper()
				if more, err := s.process(ctx); err != nil || !more {
					t.Fatalf("process: %v (%v)", more, err)
				}
			}
			command := func(id, body, assignee string) {
				t.Helper()
				if err := s.Enqueue(ctx, Message{Channel: chat, Sender: creator, ID: id, Body: body, Mentions: []string{assignee}, Time: time.Now()}); err != nil {
					t.Fatal(err)
				}
				process()
			}
			makeDue := func() {
				t.Helper()
				if _, err := s.DB.ExecContext(ctx, `UPDATE reminders SET retry_at=1 WHERE channel=? AND task_id=1 AND retry_at IS NOT NULL`, chat); err != nil {
					t.Fatal(err)
				}
			}
			deliver := func() {
				t.Helper()
				if err := s.Reminders(ctx); err != nil {
					t.Fatal(err)
				}
			}

			due := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Minute)
			command("add", "/task add Review the report | "+due.Format("2006-01-02 15:04"), original)
			deliver()
			if len(sender.sent) != 0 {
				t.Fatal("delivered before the scheduled time")
			}
			makeDue()
			deliver()
			deliver()
			if len(sender.sent) != 1 || len(sender.sent[0].mentions) != 1 || sender.sent[0].mentions[0] != original {
				t.Fatalf("first reminder: %+v", sender.sent)
			}
			tasks, err := s.TaskList(ctx)
			if err != nil || len(tasks) != 1 || tasks[0].Priority != priority || !tasks[0].RemindAt.Valid || !tasks[0].SentAt.Valid ||
				tasks[0].RemindAt.Int64-tasks[0].SentAt.Int64 != int64(hours*3600) {
				t.Fatalf("next reminder for P%d should be in %dh: %+v (%v)", priority, hours, tasks, err)
			}

			command("reassign", "change task #1 to [member 1]", current)
			makeDue()
			deliver()
			if len(sender.sent) != 2 || sender.sent[1].id == sender.sent[0].id || len(sender.sent[1].mentions) != 1 || sender.sent[1].mentions[0] != current {
				t.Fatalf("follow-up after reassignment: %+v", sender.sent)
			}
			// The current assignee can still complete the task from the first reminder.
			if matched, err := s.EnqueueTaskCompletion(ctx, TaskCompletion{Channel: chat, Sender: current, ID: "done", TargetID: sender.sent[0].id, Reaction: true, Time: time.Now()}); err != nil || !matched {
				t.Fatalf("task completion: %v (%v)", matched, err)
			}
			process()
			makeDue()
			deliver()
			if remaining, err := s.ReminderList(ctx); err != nil || len(remaining) != 0 || len(sender.sent) != 2 {
				t.Fatalf("completed task still has reminders: %+v (%v), sends: %+v", remaining, err, sender.sent)
			}
		})
	}
}

func TestManualPriorityChangeUpdatesOnlyPendingFollowUps(t *testing.T) {
	s, sender, _ := testService(t)
	s.AI = nil
	ctx := t.Context()
	const chat, other = "111@g.us", "222@g.us"
	addFoodPollTestGroup(t, s, chat, "Crew", true)
	addFoodPollTestGroup(t, s, other, "Directors", true)
	command := func(channel, body, want string) {
		t.Helper()
		if err := s.Enqueue(ctx, Message{Channel: channel, Sender: "111@lid", ID: body, Body: body, Time: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if more, err := s.process(ctx); err != nil || !more {
			t.Fatalf("process %q: %v (%v)", body, more, err)
		}
		if sent, err := s.sendReply(ctx); err != nil || !sent || !strings.Contains(sender.sent[len(sender.sent)-1].text, want) {
			t.Fatalf("reply to %q did not contain %q: %+v (%v)", body, want, sender.sent, err)
		}
	}
	assertTask := func(channel string, priority int, due int64) {
		t.Helper()
		tasks, err := s.TaskList(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, task := range tasks {
			if task.Channel == channel && task.ID == 1 {
				if task.Priority != priority || task.RemindAt.Valid != (due != 0) || task.RemindAt.Int64 != due {
					t.Fatalf("want P%d with next reminder %d: %+v", priority, due, task)
				}
				return
			}
		}
		t.Fatalf("task #1 not found in %s", channel)
	}

	first := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Minute)
	command(chat, "/task add Review report | "+first.Format("2006-01-02 15:04"), "Task #1")
	command(other, "/task add Check inventory", "Task #1")
	command(chat, "change task #1 to P2", "Task #1 is now P2.")
	command(chat, "change task #1 to P6", "Choose a priority from P1 to P5.")
	assertTask(chat, 2, first.Unix())
	assertTask(other, DefaultTaskPriority, 0)

	lastSent := time.Now().Add(-2 * time.Hour)
	originalNext := lastSent.Add(6 * time.Hour).Unix()
	if _, err := s.DB.ExecContext(ctx, `UPDATE reminders SET sent_at=?, due_at=?, retry_at=? WHERE channel=? AND task_id=1`, lastSent.Unix(), originalNext, originalNext, chat); err != nil {
		t.Fatal(err)
	}
	command(chat, "change task #1 to P1", "Task #1 is now P1.")
	assertTask(chat, 1, lastSent.Add(time.Hour).Unix())
	before := len(sender.sent)
	if err := s.Reminders(ctx); err != nil || len(sender.sent) != before+1 || !strings.Contains(sender.sent[before].text, "is this done yet?") {
		t.Fatalf("overdue follow-up: %+v (%v)", sender.sent[before:], err)
	}
	var lastSuccess int64
	if err := s.DB.QueryRowContext(ctx, `SELECT sent_at FROM reminders WHERE channel=? AND task_id=1`, chat).Scan(&lastSuccess); err != nil {
		t.Fatal(err)
	}
	command(chat, "Set task #1 priority to p5!", "Task #1 is now P5.")
	assertTask(chat, 5, lastSuccess+24*3600)
	command(chat, "/task done #1", "marked #1 done")
	command(chat, "change task #1 to P3", "No open task #1 in this group.")
	command(other, "change task #1 to P3", "Task #1 is now P3.")
	assertTask(other, 3, 0)
}

func TestPriorityReplyChangesTheLinkedTask(t *testing.T) {
	s, sender, _ := testService(t)
	s.AI = nil
	ctx := t.Context()
	const chat, other = "111@g.us", "222@g.us"
	addFoodPollTestGroup(t, s, chat, "Crew", true)
	addFoodPollTestGroup(t, s, other, "Directors", true)
	if _, err := s.DB.ExecContext(ctx, `UPDATE channels SET next_task=4`); err != nil {
		t.Fatal(err)
	}
	command := func(channel, id, body, target, want string, mentions ...string) {
		t.Helper()
		if err := s.Enqueue(ctx, Message{Channel: channel, Sender: "111@lid", ID: id, Body: body,
			ReplyTo: target, RequireBotReply: target != "", Mentions: mentions, Time: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if more, err := s.process(ctx); err != nil || more != (want != "") {
			t.Fatalf("process %q: %v (%v)", id, more, err)
		}
		if want != "" {
			if sent, err := s.sendReply(ctx); err != nil || !sent || !strings.Contains(sender.sent[len(sender.sent)-1].text, want) {
				t.Fatalf("reply to %q did not contain %q: %+v (%v)", id, want, sender.sent, err)
			}
		}
	}

	command(chat, "add", "/task add Pay the bill", "", "Task #4", "222@lid")
	if strings.Contains(sender.sent[0].text, "Reply “done”") {
		t.Fatalf("scheduling confirmation included completion instructions: %q", sender.sent[0].text)
	}
	assignment := sender.sent[0].id
	command(other, "add-other", "/task add Other task", "", "Task #4")
	command(other, "cross-group", "set this as P1", assignment, "")
	command(chat, "unlinked", "set this as P1", "unrelated-message", "")
	command(chat, "invalid", "set this as P6", assignment, "Choose a priority from P1 to P5.")
	command(chat, "priority", "change to p1", assignment, "Task #4 is now P1. Next reminder at ")
	if tasks, err := s.TaskList(ctx); err != nil || len(tasks) != 2 || tasks[0].Channel != chat || tasks[0].Priority != 1 || tasks[1].Priority != DefaultTaskPriority {
		t.Fatalf("priorities after replying to the assignment: %+v (%v)", tasks, err)
	}

	if _, err := s.DB.ExecContext(ctx, `UPDATE reminders SET retry_at=1 WHERE channel=? AND task_id=4`, chat); err != nil {
		t.Fatal(err)
	}
	before := len(sender.sent)
	if err := s.Reminders(ctx); err != nil || len(sender.sent) != before+1 || !strings.Contains(sender.sent[before].text, "Reply “done” or react ✅") {
		t.Fatalf("send task reminder: %+v (%v)", sender.sent[before:], err)
	}
	command(chat, "reply-to-reminder", "change to p3", sender.sent[before].id, "Task #4 is now P3. Next reminder at ")
	if tasks, err := s.TaskList(ctx); err != nil || len(tasks) != 2 || tasks[0].Priority != 3 || !tasks[0].SentAt.Valid || !tasks[0].RemindAt.Valid ||
		tasks[0].RemindAt.Int64-tasks[0].SentAt.Int64 != 12*3600 {
		t.Fatalf("follow-up after replying to the reminder: %+v (%v)", tasks, err)
	}
}

func TestLegacyReminderRestartsOnlyAfterPriorityChange(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "assistant.db")
	oldSchema := strings.Replace(Schema, taskPriorityColumn+",", "", 1)
	oldDB, err := sqlite.Open(ctx, path, oldSchema)
	if err != nil {
		t.Fatal(err)
	}
	_, err = oldDB.ExecContext(ctx, `INSERT INTO channels (jid, approved) VALUES ('111@g.us', 1);
		INSERT INTO tasks (channel, id, title, assignees, payment) VALUES ('111@g.us', 1, 'Old task', '["222@lid"]', 0);
		INSERT INTO reminders (channel, id, task_id, title, due_at, timezone, assignees, payment, message_id, sent_at)
		VALUES ('111@g.us', 1, 1, 'Old task', 1, 'UTC', '["333@lid"]', 0, 'old-reminder', 2);`)
	oldDB.Close()
	if err != nil {
		t.Fatal(err)
	}
	db, err := OpenDatabase(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sender := &fakeSender{}
	s := &Service{DB: db, Sender: sender, Location: time.UTC}
	tasks, err := s.TaskList(ctx)
	if err != nil || len(tasks) != 1 || tasks[0].Priority != DefaultTaskPriority || tasks[0].RemindAt.Valid || !tasks[0].SentAt.Valid {
		t.Fatalf("existing task after upgrade: %+v (%v)", tasks, err)
	}
	if err := s.Enqueue(ctx, Message{Channel: "111@g.us", Sender: "555@lid", ID: "priority-change", Body: "change to p1",
		ReplyTo: "old-reminder", RequireBotReply: true, Time: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if more, err := s.process(ctx); err != nil || !more {
		t.Fatalf("process legacy priority change: %v (%v)", more, err)
	}
	if sent, err := s.sendReply(ctx); err != nil || !sent || len(sender.sent) != 1 || sender.sent[0].text != "Task #1 is now P1. A reminder is due now." {
		t.Fatalf("priority confirmation: %+v (%v)", sender.sent, err)
	}
	if err := s.Reminders(ctx); err != nil || len(sender.sent) != 2 || sender.sent[1].id == "old-reminder" ||
		len(sender.sent[1].mentions) != 1 || sender.sent[1].mentions[0] != "222@lid" {
		t.Fatalf("legacy follow-up did not use a fresh message ID and current assignee: %+v (%v)", sender.sent, err)
	}
	tasks, err = s.TaskList(ctx)
	if err != nil || len(tasks) != 1 || tasks[0].Priority != 1 || !tasks[0].RemindAt.Valid || !tasks[0].SentAt.Valid ||
		tasks[0].RemindAt.Int64-tasks[0].SentAt.Int64 != 3600 {
		t.Fatalf("existing task after follow-up: %+v (%v)", tasks, err)
	}
}
