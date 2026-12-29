package group

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

type sentMessage struct {
	chat, id, text string
	mentions       []string
}

type fakeSender struct {
	sent []sentMessage
	ids  int
}

func (f *fakeSender) Ready() bool { return true }

func (f *fakeSender) NewMessageID() string {
	f.ids++
	return fmt.Sprintf("message-%d", f.ids)
}

func (f *fakeSender) Send(_ context.Context, chat, id, text string, mentions []string) error {
	f.sent = append(f.sent, sentMessage{chat, id, text, mentions})
	return nil
}

func (f *fakeSender) SendReply(ctx context.Context, chat, id, text string, original Message, mentions ...string) error {
	return f.Send(ctx, chat, id, text, mentions)
}

func (f *fakeSender) SendAttachment(ctx context.Context, chat, id string, attachment []byte) error {
	return f.Send(ctx, chat, id, string(attachment), nil)
}

type fakeAI struct {
	sentHistory [][]string
}

type interpreterFunc func(context.Context, string, ReplyContext, time.Time, string, []string, int) (Action, error)

func (fn interpreterFunc) Interpret(ctx context.Context, text string, quote ReplyContext, now time.Time, zone string, history []string, mentionCount int) (Action, error) {
	return fn(ctx, text, quote, now, zone, history, mentionCount)
}

type scheduleTestAI struct {
	Interpreter
	resolve func(Kind, string, ReplyContext) ScheduleResolution
}

func (a scheduleTestAI) ResolveSchedule(_ context.Context, kind Kind, text string, quote ReplyContext, _ time.Time, _ string) (ScheduleResolution, error) {
	return a.resolve(kind, text, quote), nil
}

func TestTimeOnlyReplyFinishesTheOriginalAssignedTask(t *testing.T) {
	s, send, _ := testService(t)
	ctx := t.Context()
	const chat, requester, requesterPhone, assignee = "111@g.us", "111@lid", "919000000001@s.whatsapp.net", "222@lid"
	const question = "What time should I remind you?"
	const request = "Contact Aimer for sales internship tomorrow. Assign to [member 1]"
	const title = "Contact Aimer for sales internship"
	addFoodPollTestGroup(t, s, chat, "Crew", true)
	stamp := time.Now().UTC()
	tomorrow := stamp.AddDate(0, 0, 1)
	due := time.Date(tomorrow.Year(), tomorrow.Month(), tomorrow.Day(), 11, 0, 0, 0, time.UTC)
	var resolutions int
	s.AI = scheduleTestAI{
		Interpreter: interpreterFunc(func(_ context.Context, text string, quote ReplyContext, _ time.Time, _ string, _ []string, mentions int) (Action, error) {
			if text == "12pm" {
				if quote.EarlierRequest != "" || !reflect.DeepEqual(quote.Chain, []ReplyTurn{{Text: question, Assistant: true}}) {
					t.Fatalf("another member picked up the pending reminder: %+v", quote)
				}
				return Action{Kind: Chat, Reply: "That clarification is for the requester."}, nil
			}
			if text != request || mentions != 1 {
				t.Fatalf("unexpected new intent: %q, mentions %d", text, mentions)
			}
			return Action{Kind: CreateReminder, Title: title, Priority: 2, MissingSchedule: "time", Recipients: []int{0}}, nil
		}),
		resolve: func(kind Kind, text string, quote ReplyContext) ScheduleResolution {
			resolutions++
			if kind != CreateReminder || text != "11am" || quote.BotMessage != question || quote.EarlierRequest != request || quote.EarlierRequestAt != stamp.Unix() {
				t.Fatalf("unexpected clarification: %s %q %+v", kind, text, quote)
			}
			return ScheduleResolution{RemindAt: due.Format("2006-01-02 15:04")}
		},
	}
	requestAndSend := func(m Message) sentMessage {
		t.Helper()
		m.Channel, m.Time = chat, stamp
		if m.Sender == "" {
			m.Sender = requester
		}
		if err := s.Enqueue(ctx, m); err != nil {
			t.Fatal(err)
		}
		if more, err := s.process(ctx); err != nil || !more {
			t.Fatalf("process %q: %v (%v)", m.ID, more, err)
		}
		if sent, err := s.sendReply(ctx); err != nil || !sent {
			t.Fatalf("send %q: %v (%v)", m.ID, sent, err)
		}
		return send.sent[len(send.sent)-1]
	}
	prompt := requestAndSend(Message{ID: "initial", Body: request, Mentions: []string{assignee}})
	if prompt.text != question {
		t.Fatalf("unexpected prompt: %q", prompt.text)
	}
	list := requestAndSend(Message{ID: "list", Body: "/task list", ReplyTo: prompt.id, RequireBotReply: true})
	if !strings.Contains(list.text, "no open tasks") {
		t.Fatalf("explicit command did not take precedence: %q", list.text)
	}
	requestAndSend(Message{ID: "other-member", Body: "12pm", Sender: assignee, ReplyTo: prompt.id, RequireBotReply: true})
	answer := requestAndSend(Message{ID: "follow-up", Body: "11am", Sender: requesterPhone, SenderAlt: requester, ReplyTo: prompt.id, RequireBotReply: true})
	want := "📋 Task #1 · " + title + "\n👤 Assigned to the tagged folks\n🚩 Priority P2\n⏰ Reminder " + due.Format("2006-01-02 15:04 MST")
	if answer.text != want {
		t.Fatalf("unexpected confirmation: %q", answer.text)
	}
	duplicate := requestAndSend(Message{ID: "second-follow-up", Body: "11am", ReplyTo: prompt.id, RequireBotReply: true})
	if resolutions != 1 || !strings.Contains(duplicate.text, "already handled") {
		t.Fatalf("old prompt was reused: attempts %d, reply %q", resolutions, duplicate.text)
	}
	tasks, err := s.TaskList(ctx)
	if err != nil || len(tasks) != 1 || tasks[0].Title != title || tasks[0].Priority != 2 || tasks[0].RemindAt.Int64 != due.Unix() {
		t.Fatalf("unexpected saved task: %+v (%v)", tasks, err)
	}
	var assigned string
	if err := s.DB.QueryRowContext(ctx, `SELECT assignees FROM tasks WHERE channel=? AND id=1`, chat).Scan(&assigned); err != nil || assigned != encodeMentions([]string{assignee}) {
		t.Fatalf("task assignee changed: %q (%v)", assigned, err)
	}
}

func TestSelfReminderTagsSenderAndSupportsCompletion(t *testing.T) {
	s, send, _ := testService(t)
	s.Location = time.FixedZone("IST", 19800)
	ctx := t.Context()
	const chat, sender, other = "123@g.us", "111@lid", "222@lid"
	const requested = "remind me to do this tomorrow at 9am"
	const quoted = "Send the invoice"
	if err := s.ObserveGroup(ctx, chat, "Crew", true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetApproval(ctx, chat, true); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().In(s.Location)
	tomorrow := stamp.AddDate(0, 0, 1)
	due := time.Date(tomorrow.Year(), tomorrow.Month(), tomorrow.Day(), 9, 0, 0, 0, s.Location)
	s.AI = interpreterFunc(func(_ context.Context, message string, quote ReplyContext, _ time.Time, _ string, _ []string, _ int) (Action, error) {
		if message != requested || quote.QuotedTask != quoted {
			t.Fatalf("unexpected reminder context: %q, %+v", message, quote)
		}
		return Action{Kind: CreateReminder, AssignToSender: true, Title: quoted, RemindAt: due.Format("2006-01-02 15:04"), Recipients: []int{0}}, nil
	})
	if err := s.Enqueue(ctx, Message{Channel: chat, Sender: sender, ID: "request", Body: requested,
		Original: "@ziqxy " + requested, QuotedTask: quoted, Mentions: []string{other}, Time: stamp}); err != nil {
		t.Fatal(err)
	}
	if more, err := s.process(ctx); !more || err != nil {
		t.Fatalf("could not process reminder: %v (%v)", more, err)
	}
	var taskAssignees, reminderAssignees string
	var savedDue int64
	err := s.DB.QueryRowContext(ctx, `SELECT t.assignees, r.assignees, r.due_at FROM tasks t JOIN reminders r
		ON r.channel=t.channel AND r.task_id=t.id WHERE t.channel=? AND t.id=1`, chat).Scan(&taskAssignees, &reminderAssignees, &savedDue)
	if err != nil || taskAssignees != encodeMentions([]string{sender}) || taskAssignees != reminderAssignees || savedDue != due.Unix() {
		t.Fatalf("wrong task or reminder: %q, %q, %d (%v)", taskAssignees, reminderAssignees, savedDue, err)
	}
	var remainingQuotes int
	if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM inbox_task_quotes`).Scan(&remainingQuotes); err != nil || remainingQuotes != 0 {
		t.Fatalf("quoted task text remained in the queue: %d (%v)", remainingQuotes, err)
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE reminders SET retry_at=1 WHERE channel=?`, chat); err != nil {
		t.Fatal(err)
	}
	if err := s.Reminders(ctx); err != nil {
		t.Fatal(err)
	}
	if len(send.sent) != 1 || send.sent[0].chat != chat || len(send.sent[0].mentions) != 1 || send.sent[0].mentions[0] != sender {
		t.Fatalf("reminder did not tag the sender in the original group: %+v", send.sent)
	}
	if matched, err := s.EnqueueTaskCompletion(ctx, TaskCompletion{Channel: chat, Sender: sender, ID: "done", TargetID: send.sent[0].id,
		Reaction: true, Time: time.Now()}); err != nil || !matched {
		t.Fatalf("task completion: %v (%v)", matched, err)
	}
	if more, err := s.process(ctx); !more || err != nil {
		t.Fatalf("could not process completion: %v (%v)", more, err)
	}
	if tasks, err := s.TaskList(ctx); err != nil || len(tasks) != 0 {
		t.Fatalf("self-reminder remained open: %+v (%v)", tasks, err)
	}
}

func TestAssignQuotedBugListCreatesSeparateTasks(t *testing.T) {
	s, send, _ := testService(t)
	ctx := t.Context()
	const chat, sender = "123@g.us", "222@lid"
	addFoodPollTestGroup(t, s, chat, "Crew", true)
	titles := []string{"when importing products, price 500 shows as .50", "POS Orders must be identified separately with the tags", "Cashfree payment"}
	stamp := time.Now().UTC()
	tomorrow := stamp.AddDate(0, 0, 1)
	due := time.Date(tomorrow.Year(), tomorrow.Month(), tomorrow.Day(), 9, 0, 0, 0, time.UTC)
	s.AI = scheduleTestAI{
		Interpreter: interpreterFunc(func(context.Context, string, ReplyContext, time.Time, string, []string, int) (Action, error) {
			t.Fatal("explicit assignment went through intent classification")
			return Action{}, nil
		}),
		resolve: func(kind Kind, text string, quote ReplyContext) ScheduleResolution {
			if kind != CreateReminder || text != "tomorrow 9am" || !strings.Contains(quote.QuotedTask, titles[0]) {
				t.Fatalf("unexpected schedule input: %s %q %+v", kind, text, quote)
			}
			return ScheduleResolution{RemindAt: due.Format("2006-01-02 15:04")}
		},
	}
	request := Message{Channel: chat, Sender: sender, ID: "request", Body: "assign me these tomorrow 9am",
		QuotedTask: "• " + strings.Join(titles, "\n• "), Time: stamp}
	for range 2 {
		if err := s.Enqueue(ctx, request); err != nil {
			t.Fatal(err)
		}
	}
	if more, err := s.process(ctx); !more || err != nil {
		t.Fatalf("could not process assignment: %v (%v)", more, err)
	}
	if more, err := s.process(ctx); more || err != nil {
		t.Fatalf("duplicate assignment was processed: %v (%v)", more, err)
	}
	if delivered, err := s.sendReply(ctx); !delivered || err != nil {
		t.Fatalf("could not send confirmation: %v (%v)", delivered, err)
	}
	want := "📋 3 tasks assigned\n• " + strings.Join(titles, "\n• ") + "\n👤 Assigned to you\n🚩 Priority P4\n⏰ Reminder " + due.Format("2006-01-02 15:04 MST")
	if len(send.sent) != 1 || send.sent[0].text != want {
		t.Fatalf("unexpected confirmation: %+v", send.sent)
	}
	tasks, err := s.TaskList(ctx)
	if err != nil || len(tasks) != len(titles) {
		t.Fatalf("unexpected saved tasks: %+v (%v)", tasks, err)
	}
	assigned := encodeMentions([]string{sender})
	for i, title := range titles {
		task := tasks[len(tasks)-1-i]
		if task.Title != title || task.RemindAt.Int64 != due.Unix() || !strings.Contains(send.sent[0].text, title) {
			t.Fatalf("unexpected task %d: %+v", i, task)
		}
		var taskOwners, reminderOwners string
		if err := s.DB.QueryRowContext(ctx, `SELECT t.assignees, r.assignees FROM tasks t JOIN reminders r
			ON r.channel=t.channel AND r.task_id=t.id WHERE t.channel=? AND t.id=?`, chat, task.ID).
			Scan(&taskOwners, &reminderOwners); err != nil || taskOwners != assigned || reminderOwners != assigned {
			t.Fatalf("wrong owners for task %d: %q, %q (%v)", task.ID, taskOwners, reminderOwners, err)
		}
	}
}

func TestQuestionWithoutAIKeepsTaskHelpExplicit(t *testing.T) {
	s := &Service{WakeWord: "@ziqxy", Location: time.UTC}
	if action, reply := s.interpret(t.Context(), "What is the distance between Jupiter and Earth?", ReplyContext{}, time.Now(), nil, 0); action.Kind != "" ||
		!strings.Contains(reply, "AI connected") || strings.Contains(reply, "/task") {
		t.Fatalf("unexpected question fallback: %+v %q", action, reply)
	}
	if _, reply := s.interpret(t.Context(), "help", ReplyContext{}, time.Now(), nil, 0); !strings.Contains(reply, "/task list") {
		t.Fatalf("explicit help did not show the commands: %q", reply)
	}
}

func TestBotReplyUsesStoredContextInTheSameChat(t *testing.T) {
	s, send, _ := testService(t)
	ctx := t.Context()
	const chat, other, private, sender = "111@g.us", "222@g.us", "111@lid", "111@lid"
	const question, answer = "How do I change a reminder?", "You can reschedule an existing task."
	addFoodPollTestGroup(t, s, chat, "Crew", true)
	addFoodPollTestGroup(t, s, other, "Other group", true)
	var calls int
	s.AI = interpreterFunc(func(_ context.Context, message string, reply ReplyContext, _ time.Time, _ string, _ []string, _ int) (Action, error) {
		calls++
		switch message {
		case question:
			return Action{Kind: Ask, Reply: answer}, nil
		case "Can you explain that?":
			if reply.BotMessage != answer || reply.EarlierRequest != question || reply.EarlierRequestAt == 0 {
				t.Fatalf("unexpected context: %+v", reply)
			}
		case "Is there a deadline?":
			if reply.BotMessage != "Food poll closes at noon." || reply.EarlierRequest != "" {
				t.Fatalf("unexpected scheduled message context: %+v", reply)
			}
		default:
			t.Fatalf("unaddressed message reached AI: %q", message)
		}
		return Action{Kind: Ask, Reply: "Here’s how."}, nil
	})
	request := func(m Message, wantReply bool) {
		t.Helper()
		m.Sender, m.Time = sender, time.Now()
		if err := s.Enqueue(ctx, m); err != nil {
			t.Fatal(err)
		}
		if more, err := s.process(ctx); err != nil || more != wantReply {
			t.Fatalf("process %q: %v (%v)", m.ID, more, err)
		}
		if sent, err := s.sendReply(ctx); err != nil || sent != wantReply {
			t.Fatalf("send %q: %v (%v)", m.ID, sent, err)
		}
	}
	request(Message{Channel: chat, ID: "question", Body: question}, true)
	answerID := send.sent[0].id
	request(Message{Channel: chat, ID: "member-follow-up", Body: "I will send", RequireBotReply: true,
		QuotedMessages: []QuotedMessage{{ID: "member-message", Text: "I tagged the team"}, {ID: answerID, Text: answer, Assistant: true}}}, false)
	request(Message{Channel: chat, ID: "unknown-author", Body: "I will send", ReplyTo: "unknown", RequireBotReply: true,
		QuotedMessages: []QuotedMessage{{ID: "unknown", Text: answer}}}, false)
	request(Message{Channel: other, ID: "foreign", Body: "Can you explain that?", ReplyTo: answerID, RequireBotReply: true}, false)
	request(Message{Channel: chat, ID: "follow-up", Body: "Can you explain that?", ReplyTo: answerID, BotQuote: "Use the stored answer", RequireBotReply: true}, true)
	request(Message{Channel: chat, ID: "food-poll-reply", Body: "Is there a deadline?", ReplyTo: "food-poll", BotQuote: "Food poll closes at noon.", RequireBotReply: true}, true)
	request(Message{Channel: private, ID: "private-question", Body: question, Personal: true}, true)
	request(Message{Channel: private, ID: "private-follow-up", Body: "Can you explain that?", ReplyTo: send.sent[3].id, Personal: true, RequireBotReply: true}, true)
	request(Message{Channel: private, ID: "unknown-private", Body: "Do it again", ReplyTo: "verification-reply", BotQuote: "Verification data", Personal: true, RequireBotReply: true}, false)
	if calls != 5 || send.sent[4].chat != private {
		t.Fatalf("AI calls %d, sends %+v", calls, send.sent)
	}
	if matched, err := s.EnqueueTaskCompletion(ctx, TaskCompletion{Channel: chat, Sender: sender, ID: "done", TargetID: answerID, Time: time.Now()}); err != nil || matched {
		t.Fatalf("ordinary bot answer matched task completion: %v (%v)", matched, err)
	}
}

func TestNestedReplyRecoversEarlierStoredMessages(t *testing.T) {
	s, send, _ := testService(t)
	ctx := t.Context()
	const chat, sender = "111@g.us", "111@lid"
	const task = "Deploy the Coolteam website"
	const request, question = "Remind me about this at 9am", "What day should I remind you?"
	addFoodPollTestGroup(t, s, chat, "Crew", true)
	stamp := time.Now().Truncate(time.Second)
	s.AI = interpreterFunc(func(_ context.Context, text string, reply ReplyContext, _ time.Time, _ string, _ []string, _ int) (Action, error) {
		var want []ReplyTurn
		answer := question
		switch text {
		case request:
			want = []ReplyTurn{{Text: task}}
		case "Today":
			want = []ReplyTurn{{Text: question, Assistant: true}, {Text: request, SentAt: stamp.Unix()}, {Text: task}}
			answer = "What time today?"
		case "8:30am":
			want = []ReplyTurn{{Text: "What time today?", Assistant: true}, {Text: "Today", SentAt: stamp.Unix()},
				{Text: question, Assistant: true}, {Text: request, SentAt: stamp.Unix()}, {Text: task}}
			answer = "Got it."
		default:
			t.Fatalf("unexpected message %q", text)
		}
		if !reflect.DeepEqual(reply.Chain, want) {
			t.Fatalf("reply to %q got chain %+v, want %+v", text, reply.Chain, want)
		}
		return Action{Kind: Chat, Reply: answer}, nil
	})
	for i, message := range []Message{
		{ID: "request", Body: request, QuotedMessages: []QuotedMessage{{ID: "task", Text: task}}},
		{ID: "day", Body: "Today", RequireBotReply: true},
		{ID: "clock", Body: "8:30am", RequireBotReply: true},
	} {
		message.Channel, message.Sender, message.Time = chat, sender, stamp
		if i > 0 {
			message.ReplyTo = send.sent[i-1].id
		}
		if err := s.Enqueue(ctx, message); err != nil {
			t.Fatal(err)
		}
		if more, err := s.process(ctx); err != nil || !more {
			t.Fatalf("process %q: %v (%v)", message.Body, more, err)
		}
		if sent, err := s.sendReply(ctx); err != nil || !sent {
			t.Fatalf("send reply to %q: %v (%v)", message.Body, sent, err)
		}
	}
}

func TestMemberReplyThreadReachesAssistant(t *testing.T) {
	s, send, _ := testService(t)
	ctx := t.Context()
	const chat = "111@g.us"
	addFoodPollTestGroup(t, s, chat, "Crew", true)
	stamp := time.Now().Truncate(time.Second)
	enqueue := func(channel, id, body string, parent QuotedMessage, untagged bool) {
		t.Helper()
		msg := Message{Channel: channel, ID: id, Sender: "111@lid", Time: stamp,
			Body: body, RequireBotReply: untagged, QuotedMessages: []QuotedMessage{parent}}
		if parent.Assistant {
			msg.ReplyTo = parent.ID
		}
		if err := s.Enqueue(ctx, msg); err != nil {
			t.Fatal(err)
		}
	}
	// WhatsApp supplies only one hop in each event. Include a branch, a replay,
	// and more than twelve turns to exercise ancestry independently of recency.
	parent := QuotedMessage{ID: "A", Text: "Original design brief"}
	want := []ReplyTurn{{Text: parent.Text}}
	for i := 0; i < 14; i++ {
		id := fmt.Sprintf("turn-%d", i)
		body := fmt.Sprintf("Design revision %d", i)
		enqueue(chat, id, body, parent, true)
		enqueue(chat, id, body, parent, true)
		enqueue(chat, "side-"+id, "Unrelated branch", parent, true)
		want = append([]ReplyTurn{{Text: body, SentAt: stamp.Unix()}}, want...)
		parent = QuotedMessage{ID: id, Text: body}
	}
	const other = "222@g.us"
	addFoodPollTestGroup(t, s, other, "Other group", true)
	enqueue(other, parent.ID, "Other thread", QuotedMessage{ID: "foreign", Text: "Private to other group"}, true)
	enqueue("333@g.us", "ignored", "Unapproved", parent, true)
	var count int
	if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM message_reply_links WHERE channel='333@g.us'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("saved unapproved reply: %d (%v)", count, err)
	}
	if processed, err := s.process(ctx); processed || err != nil {
		t.Fatalf("untagged member conversation queued work: %v (%v)", processed, err)
	}
	s.AI = interpreterFunc(func(_ context.Context, body string, reply ReplyContext, _ time.Time, _ string, history []string, _ int) (Action, error) {
		if !reflect.DeepEqual(reply.Chain, want) || strings.Contains(strings.Join(history, " "), "Unrelated branch") {
			t.Fatalf("wrong context for %q: %+v, history %q", body, reply.Chain, history)
		}
		return Action{Kind: Chat, Reply: "Summary"}, nil
	})
	enqueue(chat, "tag", "Summarize this", parent, false)
	for i := 0; i < 2; i++ {
		if ok, err := s.process(ctx); !ok || err != nil {
			t.Fatalf("process: %v (%v)", ok, err)
		}
		if ok, err := s.sendReply(ctx); !ok || err != nil {
			t.Fatalf("deliver: %v (%v)", ok, err)
		}
		if i == 0 {
			want = append([]ReplyTurn{{Text: "Summary", Assistant: true}, {Text: "Summarize this", SentAt: stamp.Unix()}}, want...)
			enqueue(chat, "follow-up", "Explain", QuotedMessage{ID: send.sent[0].id, Assistant: true}, true)
		}
	}
}

func TestAmbiguousMeetingAsksForMissingSchedule(t *testing.T) {
	now := time.Date(2026, time.November, 27, 16, 35, 0, 0, time.UTC)
	_, when, err := (Action{
		Kind: OneTimeReminder, Title: "Meeting with the team", MissingSchedule: "day_and_am_pm",
	}).validate(now, time.UTC)
	if when != 0 || err == nil || err.Error() != "What day is that, and did you mean AM or PM?" {
		t.Fatalf("ambiguous meeting returned %d and %v", when, err)
	}
	_, when, err = (Action{
		Kind: OneTimeReminder, Title: "Meeting with the team", RemindAt: "2026-11-28 15:40",
	}).validate(now, time.UTC)
	if err != nil || when != time.Date(2026, time.November, 28, 15, 40, 0, 0, time.UTC).Unix() {
		t.Fatalf("clear meeting returned %d and %v", when, err)
	}
	_, when, err = (Action{
		Kind: OneTimeReminder, Title: "Meeting with the team", RemindAt: "2026-11-27 15:40",
	}).validate(now, time.UTC)
	if when != 0 || err == nil || !strings.Contains(err.Error(), "already passed") {
		t.Fatalf("past meeting returned %d and %v", when, err)
	}
}

func (f *fakeAI) Interpret(_ context.Context, text string, _ ReplyContext, _ time.Time, _ string, history []string, _ int) (Action, error) {
	f.sentHistory = append(f.sentHistory, history)
	if strings.Contains(text, "BSNL") {
		return Action{Kind: Create, Title: "Pay BSNL WiFi", Payment: true, Recipients: []int{0}}, nil
	}
	return Action{Kind: Ask, Reply: "Yep, I can help."}, nil
}

func testService(t *testing.T) (*Service, *fakeSender, *fakeAI) {
	t.Helper()
	db, err := OpenDatabase(t.Context(), filepath.Join(t.TempDir(), "assistant.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	send, model := &fakeSender{}, &fakeAI{}
	return &Service{DB: db, AI: model, Sender: send, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Location: time.UTC, WakeWord: "@ziqxy"}, send, model
}

func TestApprovalAndHistoryAreScopedToOneChat(t *testing.T) {
	s, send, model := testService(t)
	ctx := t.Context()
	const first, second, direct = "111@g.us", "222@g.us", "100@lid"
	add := func(channel, id, text string, personal bool) {
		t.Helper()
		if err := s.Enqueue(ctx, Message{Channel: channel, Sender: "100@lid", ID: id, Body: text,
			Original: "@ziqxy " + text, Time: time.Now(), Personal: personal}); err != nil {
			t.Fatal(err)
		}
	}
	add(first, "pending", "pending-only secret", false)
	if more, err := s.process(ctx); err != nil || more {
		t.Fatalf("pending group accepted input: %v %v", more, err)
	}
	for _, channel := range []string{second, first} {
		if err := s.ObserveGroup(ctx, channel, channel, true); err != nil {
			t.Fatal(err)
		}
		if err := s.SetApproval(ctx, channel, true); err != nil {
			t.Fatal(err)
		}
	}
	add(first, "group-first", "DIRECTORS-SECRET", false)
	add(second, "group-second", "SECOND-GROUP-ONLY", false)
	add(direct, "private-first", "PRIVATE-ONLY", true)
	add(first, "group-followup", "Followup question", false)
	add(direct, "private-followup", "Followup in private", true)
	add(second, "memory", "/task memory SECRET", false)
	add(first, "memory", "/task memory SECRET", false)
	add(direct, "memory", "/task memory SECRET", true)
	for range 8 {
		if more, err := s.process(ctx); err != nil || !more {
			t.Fatalf("process: %v %v", more, err)
		}
	}
	if got := fmt.Sprint(model.sentHistory); !strings.Contains(got, "DIRECTORS-SECRET") || !strings.Contains(got, "PRIVATE-ONLY") {
		t.Fatalf("same chat history missing: %s", got)
	}
	if got := fmt.Sprint(model.sentHistory[4]); strings.Contains(got, "DIRECTORS-SECRET") || !strings.Contains(got, "PRIVATE-ONLY") {
		t.Fatalf("private AI context mixed chats: %s", got)
	}
	if got := fmt.Sprint(model.sentHistory[3]); strings.Contains(got, "PRIVATE-ONLY") || strings.Contains(got, "pending-only") {
		t.Fatalf("group AI context mixed chats: %s", got)
	}
	for range 8 {
		if more, err := s.sendReply(ctx); err != nil || !more {
			t.Fatalf("reply: %v %v", more, err)
		}
	}
	if !strings.Contains(send.sent[6].text, "DIRECTORS-SECRET") || strings.Contains(send.sent[5].text, "DIRECTORS") ||
		strings.Contains(send.sent[7].text, "DIRECTORS") {
		t.Fatalf("memory replies mixed chats: %+v", send.sent)
	}
}

func TestRecurringReminderAndAssigneeSurviveQueuedDelivery(t *testing.T) {
	s, send, _ := testService(t)
	ctx := t.Context()
	const chat, assignee = "111@g.us", "555@lid"
	if err := s.ObserveGroup(ctx, chat, "Directors", true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetApproval(ctx, chat, true); err != nil {
		t.Fatal(err)
	}
	messages := []Message{
		{Channel: chat, Sender: "111@lid", ID: "first", Body: "/task annual 11-20 | abc.com renewal", Time: time.Now()},
		{Channel: chat, Sender: "111@lid", ID: "second", Body: "BSNL WiFi is due, [member 1]", Time: time.Now(), Mentions: []string{assignee, "777@lid"}},
		{Channel: chat, Sender: "111@lid", ID: "third", Body: "/task once " + time.Now().UTC().Add(time.Hour).Format("2006-01-02 15:04") + " | Team meeting", Time: time.Now()},
	}
	for _, m := range messages {
		if err := s.Enqueue(ctx, m); err != nil {
			t.Fatal(err)
		}
		if err := s.Enqueue(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	for range messages {
		if more, err := s.process(ctx); err != nil || !more {
			t.Fatalf("process: %v %v", more, err)
		}
	}
	if more, err := s.process(ctx); err != nil || more {
		t.Fatalf("duplicate event processed: %v %v", more, err)
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE reminders SET due_at=1, retry_at=1`); err != nil {
		t.Fatal(err)
	}
	if err := s.Reminders(ctx); err != nil {
		t.Fatal(err)
	}
	if len(send.sent) != 3 || !strings.Contains(send.sent[0].text, "Hey everyone") || len(send.sent[0].mentions) != 0 ||
		send.sent[1].chat != chat || !strings.Contains(send.sent[1].text, "did you pay") ||
		len(send.sent[1].mentions) != 1 || send.sent[1].mentions[0] != assignee || !strings.Contains(send.sent[2].text, "Team meeting") {
		t.Fatalf("unexpected deliveries: %+v", send.sent)
	}
	remaining, err := s.ReminderList(ctx)
	if err != nil || len(remaining) != 2 {
		t.Fatalf("upcoming reminders: %+v, %v", remaining, err)
	}
	var next time.Time
	for _, reminder := range remaining {
		if reminder.AnnualDay != "" {
			next = time.Unix(reminder.DueAt, 0).UTC()
		}
	}
	if next.Format("01-02 15:04") != "11-20 09:00" || !next.After(time.Now()) {
		t.Fatalf("next yearly occurrence %v", next)
	}
}

func TestTaskNumberReplyRestoresOriginalAssignee(t *testing.T) {
	s, send, _ := testService(t)
	ctx := t.Context()
	const chat, requester, owner = "111@g.us", "222@lid", "333@lid"
	const request = "Assign this to [member 1]"
	addFoodPollTestGroup(t, s, chat, "Crew", true)
	s.AI = interpreterFunc(func(_ context.Context, text string, quote ReplyContext, _ time.Time, _ string, _ []string, mentions int) (Action, error) {
		if text == request {
			return Action{Kind: Chat, Reply: ReassignNumberPrompt}, nil
		}
		if text == "1" && quote.sourceSeq == 0 {
			if mentions != 0 || quote.TaskID != 0 {
				t.Fatalf("another member inherited the original request: %+v, mentions %d", quote, mentions)
			}
			return Action{Kind: Chat, Reply: "Which request?"}, nil
		}
		if text != "1" || quote.TaskID != 1 || quote.EarlierRequest != request || mentions != 1 {
			t.Fatalf("lost assignment context: %q %+v, mentions %d", text, quote, mentions)
		}
		return Action{Kind: Reassign, TaskID: quote.TaskID, Recipients: []int{0}}, nil
	})
	message := func(sender, id, body, reply string, mentions ...string) sentMessage {
		t.Helper()
		if err := s.Enqueue(ctx, Message{Channel: chat, Sender: sender, ID: id, Body: body, ReplyTo: reply, Mentions: mentions, Time: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if ok, err := s.process(ctx); !ok || err != nil {
			t.Fatalf("process %q: %v (%v)", body, ok, err)
		}
		if ok, err := s.sendReply(ctx); !ok || err != nil {
			t.Fatalf("deliver reply to %q: %v (%v)", body, ok, err)
		}
		return send.sent[len(send.sent)-1]
	}
	message(requester, "create", "/task add Logos", "")
	question := message(requester, "assign", request, "", owner)
	message(owner, "other-answer", "1", question.id)
	answer := message(requester, "answer", "1", question.id)
	var stored string
	if err := s.DB.QueryRowContext(ctx, `SELECT assignees FROM tasks WHERE channel=? AND id=1`, chat).Scan(&stored); err != nil ||
		stored != encodeMentions([]string{owner}) || !strings.Contains(answer.text, "task #1 is for") {
		t.Fatalf("assignment after clarification: %q, %q (%v)", stored, answer.text, err)
	}
}

func TestReassignTaskWithNativeTagAndKeepReminder(t *testing.T) {
	s, send, _ := testService(t)
	s.AI = nil
	ctx := t.Context()
	const chat, other, person = "111@g.us", "222@g.us", "333@lid"
	addFoodPollTestGroup(t, s, chat, "Crew", true)
	addFoodPollTestGroup(t, s, other, "Directors", true)
	due := time.Now().UTC().Add(3 * time.Hour).Truncate(time.Minute)
	for i, tc := range []struct {
		channel, body, want string
		mentions            []string
	}{
		{chat, "/task add Fill the container | " + due.Format("2006-01-02 15:04"), "Task #1", nil},
		{other, "/task add Same number, other group", "Task #1", nil},
		{chat, "Change #1 everyone to CEO", "Tag them here", nil},
		{chat, "Change the task #1 from everyone to CEO", "Tag them here", nil},
		{chat, "assign task to remove [member 1]", "Tag the person you want to assign it to", []string{person}},
		{chat, "change task #1 to [member 1]", "task #1 is for the tagged folks", []string{person}},
	} {
		if err := s.Enqueue(ctx, Message{Channel: tc.channel, Sender: "444@lid", ID: fmt.Sprint(i), Body: tc.body, Time: time.Now(), Mentions: tc.mentions}); err != nil {
			t.Fatal(err)
		}
		if more, err := s.process(ctx); err != nil || !more {
			t.Fatalf("process %q: %v %v", tc.body, more, err)
		}
		if delivered, err := s.sendReply(ctx); err != nil || !delivered || !strings.Contains(send.sent[i].text, tc.want) {
			t.Fatalf("reply to %q: %+v (%v)", tc.body, send.sent, err)
		}
	}
	var count int
	var crewOwner, otherOwner, reminderOwner string
	var reminderDue int64
	if err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM tasks`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("task count: %d (%v)", count, err)
	}
	if err := s.DB.QueryRowContext(ctx, `SELECT t.assignees, r.assignees, r.due_at FROM tasks t JOIN reminders r
		ON r.channel=t.channel AND r.task_id=t.id WHERE t.channel=? AND t.id=1`, chat).Scan(&crewOwner, &reminderOwner, &reminderDue); err != nil ||
		crewOwner != encodeMentions([]string{person}) || reminderOwner != crewOwner || reminderDue != due.Unix() {
		t.Fatalf("task owner %q, reminder owner %q, due %d (%v)", crewOwner, reminderOwner, reminderDue, err)
	}
	if err := s.DB.QueryRowContext(ctx, `SELECT assignees FROM tasks WHERE channel=? AND id=1`, other).Scan(&otherOwner); err != nil || otherOwner != "[]" {
		t.Fatalf("other group's task owner was changed: %q (%v)", otherOwner, err)
	}

	const requester = "444@lid"
	if err := s.Enqueue(ctx, Message{Channel: chat, Sender: requester, ID: "self", Body: "assign task #1 to me", Time: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if more, err := s.process(ctx); err != nil || !more {
		t.Fatalf("process self-reassignment: %v (%v)", more, err)
	}
	if delivered, err := s.sendReply(ctx); err != nil || !delivered || !strings.Contains(send.sent[len(send.sent)-1].text, "task #1 is for you") {
		t.Fatalf("self-reassignment reply: %+v (%v)", send.sent, err)
	}
	if err := s.DB.QueryRowContext(ctx, `SELECT t.assignees, r.assignees, r.due_at FROM tasks t JOIN reminders r
		ON r.channel=t.channel AND r.task_id=t.id WHERE t.channel=? AND t.id=1`, chat).Scan(&crewOwner, &reminderOwner, &reminderDue); err != nil ||
		crewOwner != encodeMentions([]string{requester}) || reminderOwner != crewOwner || reminderDue != due.Unix() {
		t.Fatalf("self-reassigned task owner %q, reminder owner %q, due %d (%v)", crewOwner, reminderOwner, reminderDue, err)
	}
}
