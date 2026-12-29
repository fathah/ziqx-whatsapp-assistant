package group

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const botQuoteSchema = `
CREATE INDEX IF NOT EXISTS inbox_reply_message ON inbox (channel, reply_id) WHERE reply_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS inbox_incoming_message ON inbox (channel, message_id);
CREATE TABLE IF NOT EXISTS inbox_bot_quotes (
    inbox_seq INTEGER PRIMARY KEY REFERENCES inbox(seq),
    text TEXT NOT NULL,
    earlier_request TEXT NOT NULL,
    earlier_request_at INTEGER NOT NULL,
    task_id INTEGER NOT NULL,
    source_seq INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS inbox_schedule_drafts (
    inbox_seq INTEGER PRIMARY KEY REFERENCES inbox(seq),
    draft TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS inbox_reply_chains (
    inbox_seq INTEGER PRIMARY KEY REFERENCES inbox(seq),
    chain TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS message_reply_links (
    channel TEXT NOT NULL REFERENCES channels(jid),
    message_id TEXT NOT NULL,
    sender_alt TEXT NOT NULL,
    observed INTEGER NOT NULL,
    parent_id TEXT NOT NULL,
    parent_text TEXT NOT NULL,
    parent_assistant INTEGER NOT NULL,
    PRIMARY KEY (channel, message_id)
);
`

type QuotedMessage struct {
	ID, Text  string
	Assistant bool
}

type ReplyTurn struct {
	Text      string `json:"text"`
	Assistant bool   `json:"assistant,omitempty"`
	SentAt    int64  `json:"sent_at,omitempty"`
	TaskID    int64  `json:"task_id,omitempty"`
}

type ReplyContext struct {
	QuotedTask, BotMessage, EarlierRequest string
	SenderName                             string
	EarlierRequestAt, TaskID               int64
	MeetingID, MeetingStartsAt             int64
	MeetingNeedsTime                       bool
	Chain                                  []ReplyTurn
	sourceSeq, forwardSeq                  int64
}

type ScheduleResolution struct {
	RemindAt, MissingSchedule string
}

type scheduleResolver interface {
	ResolveSchedule(context.Context, Kind, string, ReplyContext, time.Time, string) (ScheduleResolution, error)
}

type scheduleDraft struct {
	Action     Action
	Assignees  []string
	Request    string
	ReceivedAt int64
}

func (s *Service) resumeSchedule(ctx context.Context, draftJSON, body string, quote ReplyContext, now time.Time) (*scheduleDraft, string, error) {
	if draftJSON == "" {
		return nil, "I’ve already handled that scheduling question.", nil
	}
	resolver, ok := s.AI.(scheduleResolver)
	if !ok {
		return nil, "I need my text provider connected to finish scheduling that.", nil
	}
	var draft scheduleDraft
	if err := json.Unmarshal([]byte(draftJSON), &draft); err != nil {
		return nil, "", err
	}
	quote.EarlierRequest, quote.EarlierRequestAt = draft.Request, draft.ReceivedAt
	resolution, err := resolver.ResolveSchedule(ctx, draft.Action.Kind, body, quote, now.In(s.Location), s.Location.String())
	if errors.Is(err, ErrTextProviderMissing) {
		return nil, "I need my text provider connected to finish scheduling that.", nil
	}
	if err != nil {
		if ctx.Err() == nil {
			s.Log.Warn("schedule clarification unavailable", "error", err)
		}
		return nil, "My AI hit a snag. Try again in a bit?", nil
	}
	if resolution.RemindAt == "" && resolution.MissingSchedule == "" {
		return nil, "", nil
	}
	draft.Action.RemindAt, draft.Action.MissingSchedule = resolution.RemindAt, resolution.MissingSchedule
	return &draft, "", nil
}

func (s *Service) assignQuotedTasks(ctx context.Context, reply ReplyContext, schedule string, now time.Time) (Action, string) {
	quote := reply.QuotedTask
	if reply.BotMessage != "" || strings.TrimSpace(quote) == "" {
		return Action{}, "Reply to the message with the tasks you want me to assign."
	}
	if len(quote) > maxRequestBytes {
		return Action{}, "That message is too long to use as tasks. Reply to a shorter list."
	}
	titles := quotedTaskTitles(quote)
	action := Action{Kind: Create, AssignToSender: true}
	if len(titles) == 1 {
		action.Title = titles[0]
	} else {
		action.Titles = titles
	}
	if schedule == "" {
		return action, ""
	}
	resolver, ok := s.AI.(scheduleResolver)
	if !ok {
		return Action{}, "I need my text provider connected to help with that."
	}
	resolution, err := resolver.ResolveSchedule(ctx, CreateReminder, schedule, reply, now.In(s.Location), s.Location.String())
	if errors.Is(err, ErrTextProviderMissing) {
		return Action{}, "I need my text provider connected to help with that."
	}
	if err != nil {
		if ctx.Err() == nil {
			s.Log.Warn("quoted assignment schedule unavailable", "error", err)
		}
		return Action{}, "My AI hit a snag. Try again in a bit?"
	}
	action.Kind, action.RemindAt, action.MissingSchedule = CreateReminder, resolution.RemindAt, resolution.MissingSchedule
	return action, ""
}

func resolveBotReply(ctx context.Context, tx *sql.Tx, m Message) (ReplyContext, error) {
	var reply ReplyContext
	// Only assistant inbox replies can provide context in private chats. Verification replies live separately.
	err := tx.QueryRowContext(ctx, `SELECT substr(answer_text,1,2000),
		CASE WHEN sender IN (?,?) THEN substr(context_text,1,500) ELSE '' END, received_at,
		CASE WHEN sender IN (?,?) OR EXISTS (SELECT 1 FROM client_drafts WHERE inbox_seq=inbox.seq) THEN seq ELSE 0 END
		FROM inbox WHERE channel=? AND reply_id=? AND answer_text IS NOT NULL`,
		m.Sender, m.SenderAlt, m.Sender, m.SenderAlt, m.Channel, m.ReplyTo).Scan(&reply.BotMessage, &reply.EarlierRequest, &reply.EarlierRequestAt, &reply.sourceSeq)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ReplyContext{}, err
	}
	if m.Personal {
		return reply, nil
	}
	// A forwarded client message (including a captionless attachment) is
	// a request for a fresh draft, never a confirmation of the earlier one.
	err = tx.QueryRowContext(ctx, `SELECT r.draft_seq FROM client_replies r JOIN inbox i ON i.seq=r.draft_seq
		WHERE i.channel=? AND ((r.reply_id=? AND r.text IS NULL) OR (r.attachment_id=? AND r.retry_at IS NULL))`,
		m.Channel, m.ReplyTo, m.ReplyTo).Scan(&reply.forwardSeq)
	if !errors.Is(err, sql.ErrNoRows) {
		return reply, err
	}
	err = tx.QueryRowContext(ctx, `SELECT meeting_id, needs_time, text FROM meeting_messages
		WHERE channel=? AND message_id=?`, m.Channel, m.ReplyTo).
		Scan(&reply.MeetingID, &reply.MeetingNeedsTime, &reply.BotMessage)
	if !errors.Is(err, sql.ErrNoRows) {
		return reply, err
	}
	if reply.BotMessage == "" {
		reply.BotMessage = m.BotQuote
	}
	reply.TaskID, err = taskIDForMessage(ctx, tx, m.Channel, m.ReplyTo, false)
	if errors.Is(err, sql.ErrNoRows) {
		return reply, nil
	}
	if err != nil {
		return ReplyContext{}, err
	}
	if reply.BotMessage == "" {
		err = tx.QueryRowContext(ctx, `SELECT title FROM tasks WHERE channel=? AND id=?`, m.Channel, reply.TaskID).Scan(&reply.BotMessage)
	}
	return reply, err
}

// Store each edge once. WhatsApp often embeds only the immediate parent.
func saveReplyLinks(ctx context.Context, tx *sql.Tx, m Message, botMessage string) error {
	quotes := m.QuotedMessages
	if m.Personal {
		quotes = nil
	}
	if botMessage != "" {
		parent := QuotedMessage{ID: m.ReplyTo, Text: botMessage, Assistant: true}
		if len(quotes) > 0 && quotes[0].ID == m.ReplyTo {
			quotes = append([]QuotedMessage{parent}, quotes[1:]...)
		} else {
			quotes = []QuotedMessage{parent}
		}
	}
	id := m.ID
	for i, parent := range quotes {
		_, err := tx.ExecContext(ctx, `INSERT INTO message_reply_links
			(channel,message_id,sender_alt,observed,parent_id,parent_text,parent_assistant) VALUES (?,?,?,?,?,?,?)
			ON CONFLICT(channel,message_id) DO UPDATE SET sender_alt=excluded.sender_alt, observed=1,
			parent_id=excluded.parent_id, parent_text=excluded.parent_text, parent_assistant=excluded.parent_assistant
			WHERE message_reply_links.observed=0 AND excluded.observed=1`,
			m.Channel, id, m.SenderAlt, i == 0, parent.ID, parent.Text, parent.Assistant)
		if err != nil {
			return err
		}
		id = parent.ID
	}
	return nil
}

func loadReplyChain(ctx context.Context, db *sql.DB, channel, sender, messageID string) ([]ReplyTurn, error) {
	var chain []ReplyTurn
	seen := map[string]bool{messageID: true}
	var senderAlt string
	current := messageID
	for {
		var parent QuotedMessage
		var alt string
		var linkedTask int64
		err := db.QueryRowContext(ctx, `SELECT l.parent_id,l.parent_text,l.parent_assistant,l.sender_alt,COALESCE(t.task_id,0)
			FROM message_reply_links l LEFT JOIN task_messages t ON t.channel=l.channel AND t.message_id=l.parent_id
			WHERE l.channel=? AND l.message_id=?`, channel, current).
			Scan(&parent.ID, &parent.Text, &parent.Assistant, &alt, &linkedTask)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return nil, err
		}
		if seen[parent.ID] {
			break
		}
		seen[parent.ID] = true
		if current == messageID {
			senderAlt = alt
		}
		var requestID, request, answer, legacyChain string
		var received int64
		var otherMembersDraft bool
		err = db.QueryRowContext(ctx, `SELECT i.message_id, i.context_text, i.received_at,
			COALESCE(CASE WHEN i.reply_id=? THEN i.answer_text END,''), COALESCE(r.chain,'[]'),
			i.reply_id IS ? AND i.sender NOT IN (?,?) AND EXISTS (SELECT 1 FROM inbox_schedule_drafts WHERE inbox_seq=i.seq)
			FROM inbox i LEFT JOIN inbox_reply_chains r ON r.inbox_seq=i.seq
			WHERE i.channel=? AND ((i.reply_id=? AND i.answer_text IS NOT NULL) OR (NOT ? AND i.message_id=?))
			ORDER BY i.seq DESC LIMIT 1`, parent.ID, parent.ID, sender, senderAlt, channel,
			parent.ID, parent.Assistant, parent.ID).Scan(&requestID, &request, &received, &answer, &legacyChain, &otherMembersDraft)
		if errors.Is(err, sql.ErrNoRows) {
			chain = appendReplyTurn(chain, ReplyTurn{Text: parent.Text, Assistant: parent.Assistant, TaskID: linkedTask})
			current = parent.ID
			continue
		}
		if err != nil {
			return nil, err
		}
		chain = appendReplyTurn(chain, ReplyTurn{Text: answer, Assistant: true, TaskID: linkedTask})
		if otherMembersDraft || requestID != parent.ID && seen[requestID] {
			break
		}
		chain = appendReplyTurn(chain, ReplyTurn{Text: request, SentAt: received})
		seen[requestID] = true
		current = requestID
		if legacyChain != "[]" {
			// Older installations saved the ancestors as a snapshot.
			var ancestors []ReplyTurn
			if err := json.Unmarshal([]byte(legacyChain), &ancestors); err != nil {
				return nil, err
			}
			chain = append(chain, ancestors...)
			break
		}
	}
	return chain, nil
}

func appendReplyTurn(chain []ReplyTurn, turn ReplyTurn) []ReplyTurn {
	if turn.Text == "" {
		return chain
	}
	return append(chain, turn)
}
