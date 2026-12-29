package group

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"ziqx/whatsapp-assistant/internal/sqlite"
)

const taskPriorityColumn = `priority INTEGER NOT NULL DEFAULT 4 CHECK (priority BETWEEN 1 AND 5)`
const maxRequestBytes = 8000

const Schema = `
CREATE TABLE IF NOT EXISTS channels (
    jid TEXT PRIMARY KEY,
    name TEXT NOT NULL DEFAULT '',
    approved INTEGER NOT NULL DEFAULT 0,
    approved_since INTEGER NOT NULL DEFAULT 0,
    present INTEGER NOT NULL DEFAULT 1,
    personal INTEGER NOT NULL DEFAULT 0,
    next_task INTEGER NOT NULL DEFAULT 1,
    next_reminder INTEGER NOT NULL DEFAULT 1
);
CREATE TABLE IF NOT EXISTS tasks (
    channel TEXT NOT NULL REFERENCES channels(jid),
    id INTEGER NOT NULL,
    title TEXT NOT NULL,
    completed_at INTEGER,
    assignees TEXT NOT NULL,
    payment INTEGER NOT NULL,
    ` + taskPriorityColumn + `,
    PRIMARY KEY (channel, id)
);
CREATE TABLE IF NOT EXISTS reminders (
    channel TEXT NOT NULL REFERENCES channels(jid),
    id INTEGER NOT NULL,
    task_id INTEGER,
    title TEXT NOT NULL,
    due_at INTEGER NOT NULL,
    annual_day TEXT NOT NULL DEFAULT '',
    annual_time TEXT NOT NULL DEFAULT '',
    timezone TEXT NOT NULL,
    assignees TEXT NOT NULL,
    payment INTEGER NOT NULL,
    sent_at INTEGER,
    cancelled_at INTEGER,
    message_id TEXT NOT NULL,
    retry_at INTEGER,
    attempts INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (channel, id),
    UNIQUE (channel, task_id),
    FOREIGN KEY (channel, task_id) REFERENCES tasks(channel, id)
);
CREATE INDEX IF NOT EXISTS reminders_due ON reminders (retry_at) WHERE cancelled_at IS NULL;
CREATE TABLE IF NOT EXISTS inbox (
    seq INTEGER PRIMARY KEY,
    channel TEXT NOT NULL REFERENCES channels(jid),
    sender TEXT NOT NULL,
    message_id TEXT NOT NULL,
    body TEXT,
    memory TEXT NOT NULL,
    context_text TEXT NOT NULL,
    assignees TEXT NOT NULL,
    received_at INTEGER NOT NULL,
    processed_at INTEGER,
    reply TEXT,
    answer_text TEXT,
    reply_id TEXT,
    retry_at INTEGER,
    attempts INTEGER NOT NULL DEFAULT 0,
    UNIQUE (channel, sender, message_id)
);
CREATE INDEX IF NOT EXISTS inbox_context ON inbox (channel, seq);
CREATE INDEX IF NOT EXISTS inbox_pending ON inbox (seq) WHERE body IS NOT NULL;
CREATE INDEX IF NOT EXISTS inbox_replies ON inbox (retry_at) WHERE reply IS NOT NULL;
CREATE TABLE IF NOT EXISTS inbox_task_quotes (
    inbox_seq INTEGER PRIMARY KEY REFERENCES inbox(seq),
    text TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS settings (
    name TEXT PRIMARY KEY,
    value INTEGER NOT NULL
);
INSERT OR IGNORE INTO settings (name, value) VALUES ('paused', 0);
CREATE TABLE IF NOT EXISTS assistant_identity (
    id INTEGER PRIMARY KEY CHECK (id=1),
    phone TEXT NOT NULL
);
` + foodPollSchema + authReplySchema + taskCompletionSchema + botQuoteSchema + peopleSchema + clientSchema + clientMessageSchema + clientReplySchema + clientHistorySchema + knowledgeSchema + meetingSchema

func OpenDatabase(ctx context.Context, path string) (*sql.DB, error) {
	db, err := sqlite.Open(ctx, path, Schema)
	if err != nil {
		return nil, err
	}
	var hasPriority bool
	err = db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pragma_table_info('tasks') WHERE name='priority')`).Scan(&hasPriority)
	if err == nil && !hasPriority {
		_, err = db.ExecContext(ctx, `ALTER TABLE tasks ADD COLUMN `+taskPriorityColumn)
	}
	if err == nil {
		err = migrateFoodPollTea(ctx, db)
	}
	if err == nil {
		err = migratePersonRoles(ctx, db)
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

type Sender interface {
	Ready() bool
	NewMessageID() string
	Send(ctx context.Context, channel, id, text string, mentions []string) error
	SendReply(ctx context.Context, channel, id, text string, original Message, mentions ...string) error
	SendAttachment(ctx context.Context, channel, id string, attachment []byte) error
}

type Service struct {
	DB                 *sql.DB
	AI                 Interpreter
	Sender             Sender
	Log                *slog.Logger
	Location           *time.Location
	WakeWord           string
	VerificationPhone  string
	LookupAlternateJID func(context.Context, string) string
	Calendar           MeetingCalendar
	sends              sync.Mutex
}

type Message struct {
	Channel, Sender, ID, Body, Original string
	QuotedTask, ReplyTo, BotQuote       string
	SenderAlt                           string
	QuotedMessages                      []QuotedMessage
	ClientAttachment                    []byte
	ClientMedia                         string
	FromMe, HistoryOnly                 bool
	Time                                time.Time
	Mentions                            []string
	Personal                            bool
	RequireBotReply                     bool
}

type Task struct {
	Channel  string
	ID       int64
	Title    string
	Priority int
	RemindAt sql.NullInt64
	SentAt   sql.NullInt64
}

func (s *Service) Enqueue(ctx context.Context, m Message) error {
	now := time.Now()
	if m.Channel == "" || m.ID == "" || m.Sender == "" || m.Time.IsZero() || m.Time.After(now.Add(2*time.Minute)) {
		return nil
	}
	var pending any = m.Body
	if m.Time.Before(now.Add(-24 * time.Hour)) {
		pending = nil
	}
	if m.Personal {
		// A fast reply can arrive before sendClientMessage commits the send.
		s.sends.Lock()
		defer s.sends.Unlock()
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if m.Personal {
		matched, err := s.recordPrivateMessage(ctx, tx, m, pending != nil)
		if err != nil {
			return err
		}
		if matched {
			return tx.Commit()
		}
	}
	if len(m.ClientAttachment) != 0 {
		return nil
	}
	var quote ReplyContext
	if m.ReplyTo != "" && (pending != nil || m.RequireBotReply) {
		quote, err = resolveBotReply(ctx, tx, m)
		if err != nil {
			return err
		}
		if code := TaskPriorityReplyCode(m.Body); pending != nil && quote.TaskID > 0 && code != "" {
			// Run the numbered command using the task ID recorded for the quoted message.
			pending = fmt.Sprintf("change task #%d to %s", quote.TaskID, code)
		}
		if pending != nil && quote.sourceSeq > 0 && quote.BotMessage == ReassignNumberPrompt {
			if id, ok := clarificationTaskNumber(m.Body); ok {
				// A number answers the same requester's question. Restore that request's
				// native mentions so its member labels still refer to the right people.
				var mentions string
				if err := tx.QueryRowContext(ctx, `SELECT assignees FROM inbox WHERE seq=?`, quote.sourceSeq).Scan(&mentions); err != nil {
					return err
				}
				if err := json.Unmarshal([]byte(mentions), &m.Mentions); err != nil {
					return err
				}
				quote.TaskID = id
			}
		}
	}
	if m.RequireBotReply && quote.BotMessage == "" && quote.forwardSeq == 0 {
		if m.Personal || len(m.QuotedMessages) == 0 {
			return nil
		}
		parent := m.QuotedMessages[0]
		if !parent.Assistant || parent.ID != m.ReplyTo {
			// Keep the thread for later addressed requests without scheduling a response.
			pending = nil
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO channels (jid, personal, approved) VALUES (?, ?, ?)`, m.Channel, m.Personal, m.Personal); err != nil {
		return err
	}
	var seq int64
	err = tx.QueryRowContext(ctx, `
		INSERT INTO inbox (channel, sender, message_id, body, memory, context_text, assignees, received_at)
		SELECT ?, ?, ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM channels WHERE jid=? AND approved=1 AND present=1 AND personal=? AND approved_since<=?)
		ON CONFLICT(channel, sender, message_id) DO NOTHING RETURNING seq`,
		m.Channel, m.Sender, m.ID, pending, m.Original, m.Body, encodeMentions(m.Mentions), m.Time.Unix(), m.Channel, m.Personal, m.Time.Unix()).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return tx.Commit()
	}
	if err != nil {
		return err
	}
	if err := s.observePerson(ctx, tx, m.Sender, m.SenderAlt); err != nil {
		return err
	}
	if quote.forwardSeq != 0 {
		// Keep the private quote out of general reply chains and discard it
		// as soon as the follow-up has been drafted.
		if pending != nil {
			if _, err := tx.ExecContext(ctx, `INSERT INTO inbox_client_forwards (inbox_seq,draft_seq,quoted_text)
				VALUES (?,?,substr(?,1,2000))`, seq, quote.forwardSeq, m.BotQuote); err != nil {
				return err
			}
		}
		return tx.Commit()
	}
	for _, jid := range m.Mentions {
		if err := s.observePerson(ctx, tx, jid, ""); err != nil {
			return err
		}
	}
	if m.QuotedTask != "" && !m.Personal && pending != nil && UsesQuotedTask(m.Body) {
		limit := 500
		if quotedAssignment(m.Body) != nil {
			limit = maxRequestBytes + 1
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO inbox_task_quotes (inbox_seq, text) VALUES (?, substr(?, 1, ?))`, seq, m.QuotedTask, limit); err != nil {
			return err
		}
	}
	if quote.BotMessage != "" && pending != nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO inbox_bot_quotes (inbox_seq,text,earlier_request,earlier_request_at,task_id,source_seq)
			VALUES (?, substr(?,1,2000), ?, ?, ?, ?)`, seq, quote.BotMessage, quote.EarlierRequest, quote.EarlierRequestAt, quote.TaskID, quote.sourceSeq); err != nil {
			return err
		}
	}
	if quote.MeetingID > 0 && pending != nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO inbox_meeting_quotes (inbox_seq, meeting_id, needs_time) VALUES (?, ?, ?)`,
			seq, quote.MeetingID, quote.MeetingNeedsTime); err != nil {
			return err
		}
	}
	if err := saveReplyLinks(ctx, tx, m, quote.BotMessage); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) IsPaused(ctx context.Context) (bool, error) {
	var paused bool
	err := s.DB.QueryRowContext(ctx, `SELECT value FROM settings WHERE name='paused'`).Scan(&paused)
	return paused, err
}

func (s *Service) SetPaused(ctx context.Context, paused bool) error {
	s.sends.Lock()
	defer s.sends.Unlock()
	_, err := s.DB.ExecContext(ctx, `UPDATE settings SET value=? WHERE name='paused'`, paused)
	return err
}

func (s *Service) TaskList(ctx context.Context) ([]Task, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT t.channel, t.id, t.title, t.priority,
		CASE WHEN r.retry_at IS NOT NULL THEN r.due_at END, r.sent_at FROM tasks t
		LEFT JOIN reminders r ON t.channel=r.channel AND t.id=r.task_id AND r.cancelled_at IS NULL
		WHERE t.completed_at IS NULL ORDER BY t.channel, t.id DESC LIMIT 100`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tasks []Task
	for rows.Next() {
		var task Task
		if err := rows.Scan(&task.Channel, &task.ID, &task.Title, &task.Priority, &task.RemindAt, &task.SentAt); err != nil {
			return nil, err
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

func (s *Service) Run(ctx context.Context) {
	var workers sync.WaitGroup
	workers.Go(func() { s.runWorker(ctx, "process chat requests", s.process) })
	if s.Calendar != nil {
		workers.Go(func() { s.runWorker(ctx, "sync Google Meet with Calendar", s.syncMeeting) })
		workers.Go(func() {
			s.runWorker(ctx, "send Google Meet messages", func(ctx context.Context) (bool, error) {
				if !s.Sender.Ready() {
					return false, nil
				}
				return s.sendMeetingMessage(ctx)
			})
		})
	}
	workers.Go(func() {
		s.runWorker(ctx, "send chat replies", func(ctx context.Context) (bool, error) {
			if !s.Sender.Ready() {
				return false, nil
			}
			if sent, err := s.sendAuthReply(ctx); err != nil || sent {
				return sent, err
			}
			if sent, err := s.sendClientMessage(ctx); err != nil || sent {
				return sent, err
			}
			if sent, err := s.sendClientReply(ctx); err != nil || sent {
				return sent, err
			}
			return s.sendReply(ctx)
		})
	})
	workers.Wait()
}

func (s *Service) runWorker(ctx context.Context, name string, next func(context.Context) (bool, error)) {
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.work(ctx, name, next)
		}
	}
}

func (s *Service) work(ctx context.Context, name string, next func(context.Context) (bool, error)) {
	for i := 0; i < 10 && ctx.Err() == nil; i++ {
		more, err := next(ctx)
		if err != nil {
			if ctx.Err() == nil {
				s.Log.Warn(name, "error", err)
			}
			return
		}
		if !more {
			return
		}
	}
}

func (s *Service) interpret(ctx context.Context, body string, quote ReplyContext, now time.Time, history []string, mentionCount int) (Action, string) {
	if len(body) > maxRequestBytes {
		return Action{}, ""
	}
	command, rest, _ := strings.Cut(strings.TrimSpace(body), " ")
	switch {
	case command == "":
		return Action{}, "Hey! What can I help with?"
	case strings.EqualFold(command, "help") && rest == "":
		return Action{}, s.help()
	case strings.EqualFold(command, "/task"):
		a, err := parseCommand(rest)
		if errors.Is(err, errInvalidTaskPriority) {
			return Action{}, err.Error()
		}
		if err != nil {
			return Action{}, s.help()
		}
		for index := range mentionCount {
			a.Recipients = append(a.Recipients, index)
		}
		return a, ""
	}
	if action, reply := parseCompletionRequest(body); action.Kind != "" || reply != "" {
		return action, reply
	}
	if action, reply := parsePriorityChange(body); action.Kind != "" || reply != "" {
		return action, reply
	}
	if TaskPriorityReplyCode(body) != "" {
		return Action{}, "Reply to one of my task confirmations or reminders to set its priority."
	}
	if action, reply := parseReassignment(body, mentionCount); action.Kind != "" || reply != "" {
		return action, reply
	}
	if assignment := quotedAssignment(body); assignment != nil {
		if _, linked := quote.TaskIDForReply(""); !linked {
			return s.assignQuotedTasks(ctx, quote, assignment[1], now)
		}
	}
	if missingTaskOwner.MatchString(strings.Trim(strings.Join(strings.Fields(body), " "), " .!?")) {
		return Action{}, "Who should take that task? Tag the person you want to assign it to."
	}
	if reply := casualReply(body); reply != "" {
		if reply == "Hey 👋" && quote.SenderName != "" {
			return Action{}, "Hey " + quote.SenderName + " 👋"
		}
		return Action{}, reply
	}
	taskText, priority, err := parsePriorityTaskRequest(body)
	if err != nil {
		return Action{}, err.Error()
	}
	if s.AI == nil {
		return Action{}, "I need my AI connected before I can answer that."
	}
	if a := namedClientAction(body); a.Kind != "" {
		return a, ""
	}
	a, err := s.AI.Interpret(ctx, taskText, quote, now.In(s.Location), s.Location.String(), history, mentionCount)
	switch {
	case errors.Is(err, ErrNoAction):
		return Action{}, ""
	case errors.Is(err, ErrTextProviderMissing):
		return Action{}, "I need my text provider connected to help with that."
	case err != nil:
		if ctx.Err() == nil {
			s.Log.Warn("task interpretation unavailable", "error", err)
		}
		return Action{}, "My AI hit a snag. Try again in a bit?"
	case a.Kind == OutsideScope:
		return Action{}, "I only know what's been shared with me in this chat."
	case a.Kind == Chat || a.Kind == Ask:
		answer := strings.TrimSpace(a.Reply)
		if len(answer) > 2000 {
			return Action{}, ""
		}
		return Action{}, answer
	}
	if priority != 0 {
		switch a.Kind {
		case OneTimeReminder:
			a.Kind = CreateReminder
			fallthrough
		case Create, CreateReminder:
			a.Priority = priority
		}
	}
	return a, ""
}

func casualReply(body string) string {
	switch strings.ToLower(strings.Join(strings.Fields(strings.Trim(body, " .!?")), " ")) {
	case "what's your name", "what’s your name", "what is your name", "whats your name", "whats ur name", "what's ur name":
		return "I’m Ziqxy 👋"
	case "hey", "hi", "hello":
		return "Hey 👋"
	case "thanks", "thank you", "good job", "nice work":
		return "Thanks 😄"
	}
	return ""
}

func (s *Service) help() string {
	return fmt.Sprintf("Hey! Try %s /task list, /task add <title> [| YYYY-MM-DD HH:MM] [| P1–P5], /task done <id>, /task remind <id> | YYYY-MM-DD HH:MM, /task once YYYY-MM-DD HH:MM | <title>, /task annual MM-DD [HH:MM] | <title>, /task reminders, /task cancel-reminder <id>, or /task memory [search]. To change priority, say %s change task #1 to P1 or reply “set this as P1” to a task message. Reminder times use %s.", s.WakeWord, s.WakeWord, s.Location)
}

func (s *Service) process(ctx context.Context) (bool, error) {
	var seq, received, completionID int64
	var channel, body, storedMentions, sender, senderAlt string
	var quote ReplyContext
	var replyChain, messageID string
	var draftJSON sql.NullString
	var personal, clientConfirmation bool
	var forwardedText string
	err := s.DB.QueryRowContext(ctx, `SELECT i.seq, i.channel, i.message_id, i.body, i.received_at, i.assignees, c.personal,
		i.sender, COALESCE(e.task_id,0), COALESCE(e.sender_alt,''), COALESCE(q.text,''),
		COALESCE(b.text,''), COALESCE(b.earlier_request,''), COALESCE(b.earlier_request_at,0), COALESCE(b.task_id,0),
		COALESCE(b.source_seq,0), d.draft, COALESCE(r.chain,'[]'), COALESCE(m.meeting_id,0), COALESCE(m.needs_time,0),
		COALESCE(linked_meeting.starts_at,0), EXISTS(SELECT 1 FROM client_drafts WHERE inbox_seq=b.source_seq),
		COALESCE(f.draft_seq,0),COALESCE(f.quoted_text,'')
		FROM inbox i JOIN channels c ON i.channel=c.jid
		LEFT JOIN task_completion_events e ON i.seq=e.inbox_seq
		LEFT JOIN inbox_task_quotes q ON i.seq=q.inbox_seq
		LEFT JOIN inbox_bot_quotes b ON i.seq=b.inbox_seq
		LEFT JOIN inbox_client_forwards f ON i.seq=f.inbox_seq
		LEFT JOIN inbox_schedule_drafts d ON b.source_seq=d.inbox_seq
		LEFT JOIN inbox_reply_chains r ON i.seq=r.inbox_seq
		LEFT JOIN inbox_meeting_quotes m ON i.seq=m.inbox_seq
		LEFT JOIN meetings linked_meeting ON m.meeting_id=linked_meeting.id
		WHERE i.body IS NOT NULL AND (SELECT value FROM settings WHERE name='paused')=0
		  AND c.approved=1 AND c.present=1
		ORDER BY i.seq LIMIT 1`).Scan(&seq, &channel, &messageID, &body, &received, &storedMentions, &personal, &sender, &completionID, &senderAlt,
		&quote.QuotedTask, &quote.BotMessage, &quote.EarlierRequest, &quote.EarlierRequestAt, &quote.TaskID, &quote.sourceSeq, &draftJSON, &replyChain,
		&quote.MeetingID, &quote.MeetingNeedsTime, &quote.MeetingStartsAt, &clientConfirmation, &quote.forwardSeq, &forwardedText)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var action Action
	var client Client
	var draft clientDraft
	var output string
	var assignees []string
	var reminder int64
	var resumed, nextDraft *scheduleDraft
	now := time.Now()
	name, setName := requestedName(body)
	regularRequest := !clientConfirmation && quote.forwardSeq == 0 && completionID == 0
	nameRequest := regularRequest && (setName || asksName(body))
	meeting := requestedMeeting(body, quote)
	if quote.forwardSeq != 0 {
		draft, output, err = s.prepareClientFollowup(ctx, quote.forwardSeq, sender, body, forwardedText)
		if err != nil {
			return false, err
		}
	}
	if regularRequest && !nameRequest {
		if replyChain == "[]" {
			quote.Chain, err = loadReplyChain(ctx, s.DB, channel, sender, messageID)
		} else {
			err = json.Unmarshal([]byte(replyChain), &quote.Chain)
		}
		if err != nil {
			return false, err
		}
		if s.AI != nil && len(body) <= maxRequestBytes {
			ctx, err = s.withKnowledge(ctx, channel, sender, personal)
			if err != nil {
				return false, err
			}
		}
		if meeting.action != "" {
			switch {
			case personal:
				output = "Ask me to schedule the meeting in the group where you want me to share it."
			case s.Calendar == nil:
				output = "Google Calendar isn’t connected yet."
			case meeting.action != "hold":
				meeting.startsAt, meeting.question = s.resolveMeetingTime(ctx, meeting, quote, time.Unix(received, 0), now)
			}
		}
	}
	if regularRequest && !nameRequest && meeting.action == "" {
		command, _, _ := strings.Cut(strings.TrimSpace(body), " ")
		isTaskCommand := strings.EqualFold(command, "/task")
		if draftJSON.Valid && len(body) <= maxRequestBytes && !isTaskCommand {
			resumed, output, err = s.resumeSchedule(ctx, draftJSON.String, body, quote, time.Unix(received, 0))
		}
		if err != nil {
			return false, err
		}
		if resumed != nil {
			action, assignees = resumed.Action, resumed.Assignees
		} else if output == "" {
			var history []string
			if s.AI != nil && len(quote.Chain) == 0 && len(body) <= maxRequestBytes && !isTaskCommand {
				history, err = s.recentContext(ctx, channel, seq)
				if err != nil {
					return false, err
				}
			}
			var mentions []string
			if err := json.Unmarshal([]byte(storedMentions), &mentions); err != nil {
				return false, err
			}
			if len(mentions) == 1 && !strings.Contains(body, MentionLabel(0)) {
				body = strings.ReplaceAll(body, "[mentioned person]", MentionLabel(0))
			}
			if !isTaskCommand {
				quote.SenderName, err = personName(ctx, s.DB, sender)
				if err != nil {
					return false, err
				}
			}
			action, output = s.interpret(ctx, body, quote, time.Unix(received, 0), history, len(mentions))
			if action.AssignToSender {
				assignees = []string{sender}
			} else {
				assignees = selectRecipients(mentions, action.Recipients)
			}
		}
		now = time.Now()
		if action.Kind == ContactClient || action.Kind == RemindClient {
			if personal {
				output = "Ask me to message the client in an approved group."
			} else {
				draft, output, err = s.prepareClientDraft(ctx, sender, body, time.Unix(received, 0), action)
				if err != nil {
					return false, err
				}
			}
		} else if action.Kind == AddClient {
			if personal {
				output = "Ask me to add the client in an approved group."
			} else {
				client, output, err = s.prepareClient(ctx, sender, body)
				if err != nil {
					return false, err
				}
			}
		} else if personal && action.Kind != "" && action.Kind != Memory {
			output = "I keep tasks and reminders in the group where they were added."
		} else if output == "" && action.Kind != "" {
			if action.Kind == Create && len(assignees) > 0 {
				action.Kind = CreateReminder
				tomorrow := now.In(s.Location).AddDate(0, 0, 1)
				action.RemindAt = tomorrow.Format("2006-01-02") + " 09:00"
			}
			action, reminder, err = action.validate(now, s.Location)
			if errors.Is(err, ErrUnclear) {
				output = "I couldn’t save that. Try it with a short title or the task number."
				if quote.QuotedTask != "" && action.AssignToSender {
					output = "I couldn’t save those tasks. Try replying to a message with shorter task descriptions."
				}
			} else if err != nil {
				output = err.Error()
				var question scheduleQuestion
				if errors.As(err, &question) {
					nextDraft = &scheduleDraft{Action: action, Assignees: assignees, Request: body, ReceivedAt: received}
					if resumed != nil {
						nextDraft.Request, nextDraft.ReceivedAt = resumed.Request, resumed.ReceivedAt
						if len(nextDraft.Request)+len(body) < 7800 {
							nextDraft.Request += "\nEarlier clarification: " + body
						}
					}
				}
			} else if (action.Kind == Create || action.Kind == CreateReminder) && !validTaskPriority(action.Priority) {
				title := action.Title
				if len(action.Titles) > 0 {
					title = strings.Join(action.Titles, "\n")
				}
				action.Priority = s.classifyTaskPriority(ctx, title, quote, time.Unix(received, 0).In(s.Location))
			}
		}
	}

	s.sends.Lock()
	defer s.sends.Unlock()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var paused bool
	if err := tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE name='paused'`).Scan(&paused); err != nil || paused {
		return false, err
	}
	var approved bool
	err = tx.QueryRowContext(ctx, `SELECT approved AND present AND EXISTS (SELECT 1 FROM inbox WHERE seq=? AND body IS NOT NULL)
		FROM channels WHERE jid=?`, seq, channel).Scan(&approved)
	if err != nil || !approved {
		return false, err
	}
	if resumed != nil && (output == "" || nextDraft != nil) {
		result, err := tx.ExecContext(ctx, `UPDATE inbox_schedule_drafts SET draft='' WHERE inbox_seq=? AND draft<>''`, quote.sourceSeq)
		if err != nil {
			return false, err
		}
		if count, err := result.RowsAffected(); err != nil || count == 0 {
			return false, err
		}
	}
	var linkedID string
	if clientConfirmation {
		output, err = s.confirmClientDraft(ctx, tx, quote.sourceSeq, seq, sender, body)
		if err != nil {
			return false, err
		}
	} else if draft.Message != "" {
		output, err = s.saveClientDraft(ctx, tx, seq, sender, draft)
		if err != nil {
			return false, err
		}
	} else if completionID != 0 {
		output, err = s.completeFromTaskMessage(ctx, tx, channel, sender, senderAlt, completionID, now.Unix())
		if err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_completion_events WHERE inbox_seq=?`, seq); err != nil {
			return false, err
		}
	} else if nameRequest {
		output, err = s.replyToNameRequest(ctx, tx, sender, name, setName, received)
		if err != nil {
			return false, err
		}
	} else if regularRequest && meeting.action != "" && output == "" {
		output, linkedID, err = s.applyMeeting(ctx, tx, channel, meeting, now.Unix())
		if err != nil {
			return false, err
		}
	} else if action.Kind == AddClient && output == "" {
		output, err = addClientFromGroup(ctx, tx, sender, client)
		if err != nil {
			return false, err
		}
	} else if output == "" && action.Kind != "" {
		if action.Kind == Create || action.Kind == CreateReminder || action.Kind == Reassign {
			linkedID = s.Sender.NewMessageID()
		}
		output, err = s.apply(ctx, tx, channel, action, reminder, now.Unix(), seq, assignees, linkedID)
		if err != nil {
			return false, err
		}
	}
	var reply, replyID any
	if output != "" {
		if linkedID == "" {
			linkedID = s.Sender.NewMessageID()
		}
		reply, replyID = output, linkedID
	}
	if nextDraft != nil {
		data, err := json.Marshal(nextDraft)
		if err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO inbox_schedule_drafts (inbox_seq, draft) VALUES (?, ?)`, seq, string(data)); err != nil {
			return false, err
		}
	}
	if quote.forwardSeq != 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM inbox_client_forwards WHERE inbox_seq=?`, seq); err != nil {
			return false, err
		}
	}
	if quote.QuotedTask != "" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM inbox_task_quotes WHERE inbox_seq=?`, seq); err != nil {
			return false, err
		}
	}
	if quote.BotMessage != "" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM inbox_bot_quotes WHERE inbox_seq=?`, seq); err != nil {
			return false, err
		}
	}
	if quote.MeetingID > 0 {
		if _, err := tx.ExecContext(ctx, `DELETE FROM inbox_meeting_quotes WHERE inbox_seq=?`, seq); err != nil {
			return false, err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE inbox SET body=NULL, processed_at=?, reply=?, answer_text=?, reply_id=?, retry_at=? WHERE seq=?`,
		now.Unix(), reply, reply, replyID, now.Unix(), seq)
	if err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func (s *Service) apply(ctx context.Context, tx *sql.Tx, channel string, a Action, reminder, now, seq int64, recipients []string, replyID string) (string, error) {
	assignees := encodeMentions(recipients)
	audience := "everyone"
	if len(recipients) > 0 {
		audience = "the tagged folks"
		if a.AssignToSender {
			audience = "you"
		}
		saved, err := savedAudience(ctx, tx, recipients)
		if err != nil {
			return "", err
		}
		if saved != "" {
			audience = saved
		}
	}
	switch a.Kind {
	case Create, CreateReminder:
		titles := a.Titles
		if len(titles) == 0 {
			titles = []string{a.Title}
		}
		var id int64
		for _, title := range titles {
			err := tx.QueryRowContext(ctx, `UPDATE channels SET next_task=next_task+1 WHERE jid=? RETURNING next_task-1`, channel).Scan(&id)
			if err != nil {
				return "", err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO tasks (channel, id, title, assignees, payment, priority) VALUES (?, ?, ?, ?, ?, ?)`,
				channel, id, title, assignees, a.Payment, a.Priority); err != nil {
				return "", err
			}
			if reminder > 0 {
				if _, err := s.putReminder(ctx, tx, channel, Reminder{TaskID: sql.NullInt64{Int64: id, Valid: true}, Title: title, DueAt: reminder, Assignees: assignees, Payment: a.Payment}); err != nil {
					return "", err
				}
			}
		}
		details := fmt.Sprintf("\n👤 Assigned to %s\n🚩 Priority P%d", audience, a.Priority)
		if reminder > 0 {
			details += "\n⏰ Reminder " + time.Unix(reminder, 0).In(s.Location).Format("2006-01-02 15:04 MST")
		}
		if len(titles) > 1 {
			return fmt.Sprintf("📋 %d tasks assigned\n• %s%s", len(titles), strings.Join(titles, "\n• "), details), nil
		}
		return fmt.Sprintf("📋 Task #%d · %s%s", id, a.Title, details), linkTaskReply(ctx, tx, channel, replyID, id)
	case AnnualReminder, OneTimeReminder:
		id, err := s.putReminder(ctx, tx, channel, Reminder{Title: a.Title, DueAt: reminder, AnnualDay: a.MonthDay, AnnualTime: a.TimeOfDay, Assignees: assignees, Payment: a.Payment})
		repeat := ""
		if a.Kind == AnnualReminder {
			repeat = " each year"
		}
		return fmt.Sprintf("Yep, I'll remind %s%s. #%d · %s · %s", audience, repeat, id, a.Title,
			time.Unix(reminder, 0).In(s.Location).Format("2006-01-02 15:04 MST")), err
	case Reschedule:
		item := Reminder{TaskID: sql.NullInt64{Int64: a.TaskID, Valid: true}, DueAt: reminder}
		err := tx.QueryRowContext(ctx, `SELECT title, assignees, payment FROM tasks WHERE channel=? AND id=? AND completed_at IS NULL`,
			channel, a.TaskID).Scan(&item.Title, &item.Assignees, &item.Payment)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Sprintf("No open task #%d in this group.", a.TaskID), nil
		}
		if err != nil {
			return "", err
		}
		_, err = s.putReminder(ctx, tx, channel, item)
		return fmt.Sprintf("Updated task #%d%s", a.TaskID, s.reminderText(reminder)), err
	case Reassign:
		result, err := tx.ExecContext(ctx, `UPDATE tasks SET assignees=? WHERE channel=? AND id=? AND completed_at IS NULL`, assignees, channel, a.TaskID)
		if err != nil {
			return "", err
		}
		count, err := result.RowsAffected()
		if count == 0 || err != nil {
			return fmt.Sprintf("No open task #%d in this group.", a.TaskID), err
		}
		_, err = tx.ExecContext(ctx, `UPDATE reminders SET assignees=? WHERE channel=? AND task_id=? AND cancelled_at IS NULL AND retry_at IS NOT NULL`,
			assignees, channel, a.TaskID)
		if err == nil {
			err = linkTaskReply(ctx, tx, channel, replyID, a.TaskID)
		}
		return fmt.Sprintf("Done, task #%d is for %s now.", a.TaskID, audience), err
	case ChangePriority:
		var assigned string
		err := tx.QueryRowContext(ctx, `UPDATE tasks SET priority=? WHERE channel=? AND id=? AND completed_at IS NULL
			RETURNING assignees`, a.Priority, channel, a.TaskID).Scan(&assigned)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Sprintf("No open task #%d in this group.", a.TaskID), nil
		}
		if err != nil {
			return "", err
		}
		// A legacy reminder keeps its sent message ID until an explicit priority change restarts it.
		seconds := followUpHours(a.Priority) * 3600
		_, err = tx.ExecContext(ctx, `UPDATE reminders SET due_at=sent_at+?,
			retry_at=MAX(sent_at+?, CASE WHEN attempts>0 AND retry_at>due_at THEN retry_at ELSE 0 END),
			message_id=CASE WHEN retry_at IS NULL THEN ? ELSE message_id END, assignees=?
			WHERE channel=? AND task_id=? AND cancelled_at IS NULL AND sent_at IS NOT NULL`,
			seconds, seconds, s.Sender.NewMessageID(), assigned, channel, a.TaskID)
		if err != nil {
			return "", err
		}
		var next sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT MAX(retry_at) FROM reminders WHERE channel=? AND task_id=? AND cancelled_at IS NULL`,
			channel, a.TaskID).Scan(&next); err != nil {
			return "", err
		}
		text := fmt.Sprintf("Task #%d is now P%d.", a.TaskID, a.Priority)
		switch {
		case !next.Valid:
			text += " Set a reminder time to start follow-ups."
		case next.Int64 <= now:
			text += " A reminder is due now."
		default:
			text += " Next reminder at " + time.Unix(next.Int64, 0).In(s.Location).Format("2006-01-02 15:04 MST") + "."
		}
		return text, nil
	case Complete:
		if len(a.TaskIDs) == 0 {
			return completeTask(ctx, tx, channel, a.TaskID, now)
		}
		replies := make([]string, 0, len(a.TaskIDs))
		for _, id := range a.TaskIDs {
			reply, err := completeTask(ctx, tx, channel, id, now)
			if err != nil {
				return "", err
			}
			replies = append(replies, reply)
		}
		return strings.Join(replies, "\n"), nil
	case CancelReminder:
		result, err := tx.ExecContext(ctx, `UPDATE reminders SET cancelled_at=?, retry_at=NULL
			WHERE channel=? AND id=? AND task_id IS NULL AND cancelled_at IS NULL AND retry_at IS NOT NULL`, now, channel, a.TaskID)
		if err != nil {
			return "", err
		}
		count, err := result.RowsAffected()
		if count == 0 || err != nil {
			return fmt.Sprintf("No active standalone reminder #%d in this group.", a.TaskID), err
		}
		return fmt.Sprintf("Okay, cancelled reminder #%d.", a.TaskID), nil
	case Memory:
		return s.memory(ctx, tx, channel, a.Query, seq)
	case RemindersList:
		return s.listReminders(ctx, tx, channel)
	case List:
		return s.list(ctx, tx, channel)
	default:
		return "", ErrUnclear
	}
}

func (s *Service) list(ctx context.Context, tx *sql.Tx, channel string) (string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT t.id, t.title, t.priority, COALESCE(r.due_at,0) FROM tasks t
		LEFT JOIN reminders r ON t.channel=r.channel AND t.id=r.task_id AND r.cancelled_at IS NULL AND r.retry_at IS NOT NULL
		WHERE t.channel=? AND t.completed_at IS NULL ORDER BY t.id DESC LIMIT 16`, channel)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, deadline int64
		var priority int
		var title string
		if err := rows.Scan(&id, &title, &priority, &deadline); err != nil {
			return "", err
		}
		if len(lines) == 15 {
			lines = append(lines, "More open tasks are available in the dashboard.")
			break
		}
		lines = append(lines, fmt.Sprintf("#%d · %s · P%d%s", id, title, priority, s.reminderText(deadline)))
	}
	if len(lines) == 0 {
		return "There are no open tasks in this group.", rows.Err()
	}
	return strings.Join(lines, "\n"), rows.Err()
}

func (s *Service) reminderText(at int64) string {
	if at == 0 {
		return ""
	}
	return " · reminder " + time.Unix(at, 0).In(s.Location).Format("2006-01-02 15:04 MST")
}

func encodeMentions(mentions []string) string {
	if len(mentions) == 0 {
		return "[]"
	}
	encoded, _ := json.Marshal(mentions)
	return string(encoded)
}

func selectRecipients(mentions []string, indexes []int) []string {
	selected := make(map[int]bool, len(indexes))
	for _, index := range indexes {
		selected[index] = true
	}
	var recipients []string
	for index, mention := range mentions {
		if selected[index] {
			recipients = append(recipients, mention)
		}
	}
	return recipients
}
