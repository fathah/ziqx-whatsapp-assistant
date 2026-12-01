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
`

type ReplyContext struct {
	QuotedTask, BotMessage, EarlierRequest string
	EarlierRequestAt, TaskID               int64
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
		CASE WHEN sender=? THEN substr(context_text,1,500) ELSE '' END, received_at,
		CASE WHEN sender=? THEN seq ELSE 0 END
		FROM inbox WHERE channel=? AND reply_id=? AND answer_text IS NOT NULL`,
		m.Sender, m.Sender, m.Channel, m.ReplyTo).Scan(&reply.BotMessage, &reply.EarlierRequest, &reply.EarlierRequestAt, &reply.sourceSeq)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return ReplyContext{}, err
	}
	if m.Personal {
		return reply, nil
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
