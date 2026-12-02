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
`

const MaxReplyChain = 12

type QuotedMessage struct {
	ID, Text  string
	Assistant bool
}

type ReplyTurn struct {
	Text      string `json:"text"`
	Assistant bool   `json:"assistant,omitempty"`
	SentAt    int64  `json:"sent_at,omitempty"`
}

type ReplyContext struct {
	QuotedTask, BotMessage, EarlierRequest string
	SenderName                             string
	EarlierRequestAt, TaskID               int64
	MeetingID, MeetingStartsAt             int64
	MeetingNeedsTime                       bool
	Chain                                  []ReplyTurn
	sourceSeq                              int64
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

func (s *Service) assignQuotedTasks(ctx context.Context, quote, schedule string, now time.Time) (Action, string) {
	if strings.TrimSpace(quote) == "" {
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
	resolution, err := resolver.ResolveSchedule(ctx, CreateReminder, schedule, ReplyContext{}, now.In(s.Location), s.Location.String())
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
		CASE WHEN sender IN (?,?) THEN seq ELSE 0 END
		FROM inbox WHERE channel=? AND reply_id=? AND answer_text IS NOT NULL`,
		m.Sender, m.SenderAlt, m.Sender, m.SenderAlt, m.Channel, m.ReplyTo).Scan(&reply.BotMessage, &reply.EarlierRequest, &reply.EarlierRequestAt, &reply.sourceSeq)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ReplyContext{}, err
	}
	if m.Personal {
		return reply, nil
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

func saveReplyChain(ctx context.Context, tx *sql.Tx, seq int64, m Message, botMessage string) error {
	quotes := m.QuotedMessages
	if m.Personal {
		// Private replies can only quote a reply found in the assistant inbox.
		quotes = nil
	}
	if botMessage != "" {
		botQuote := QuotedMessage{ID: m.ReplyTo, Text: botMessage, Assistant: true}
		if len(quotes) == 0 || quotes[0].ID != m.ReplyTo {
			quotes = []QuotedMessage{botQuote}
		} else {
			quotes = append([]QuotedMessage{botQuote}, quotes[1:]...)
		}
	}

	var chain []ReplyTurn
	for _, quoted := range quotes {
		var text, answer, previous string
		var sentAt int64
		var otherMembersDraft bool
		err := tx.QueryRowContext(ctx, `SELECT substr(i.context_text,1,2000), i.received_at,
			COALESCE(CASE WHEN i.reply_id=? THEN i.answer_text END,''), COALESCE(r.chain,'[]'),
			i.reply_id IS ? AND i.sender NOT IN (?,?) AND EXISTS (SELECT 1 FROM inbox_schedule_drafts WHERE inbox_seq=i.seq)
			FROM inbox i LEFT JOIN inbox_reply_chains r ON r.inbox_seq=i.seq
			WHERE i.channel=? AND i.seq<? AND (
				(i.reply_id=? AND i.answer_text IS NOT NULL) OR (NOT ? AND i.message_id=?))
			ORDER BY i.seq DESC LIMIT 1`, quoted.ID, quoted.ID, m.Sender, m.SenderAlt, m.Channel, seq,
			quoted.ID, quoted.Assistant, quoted.ID).Scan(&text, &sentAt, &answer, &previous, &otherMembersDraft)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		chain = appendReplyTurn(chain, ReplyTurn{Text: answer, Assistant: true})
		if otherMembersDraft {
			// Only the original requester can carry a pending task into a schedule clarification.
			break
		}
		if text != "" || answer != "" {
			chain = appendReplyTurn(chain, ReplyTurn{Text: text, SentAt: sentAt})
			var ancestors []ReplyTurn
			if err := json.Unmarshal([]byte(previous), &ancestors); err != nil {
				return err
			}
			if len(ancestors) > 0 || answer != "" {
				chain = append(chain, ancestors...)
				break
			}
		} else {
			chain = appendReplyTurn(chain, ReplyTurn{Text: quoted.Text, Assistant: quoted.Assistant})
		}
		if len(chain) >= MaxReplyChain {
			break
		}
	}
	if len(chain) == 0 {
		return nil
	}
	data, err := json.Marshal(chain[:min(len(chain), MaxReplyChain)])
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO inbox_reply_chains (inbox_seq, chain) VALUES (?, ?)`, seq, string(data))
	return err
}

func appendReplyTurn(chain []ReplyTurn, turn ReplyTurn) []ReplyTurn {
	if turn.Text == "" {
		return chain
	}
	if runes := []rune(turn.Text); len(runes) > 2000 {
		turn.Text = string(runes[:2000])
	}
	return append(chain, turn)
}
