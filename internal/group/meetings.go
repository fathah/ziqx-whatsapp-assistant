package group

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const meetingSchema = `
CREATE TABLE IF NOT EXISTS meetings (
    id INTEGER PRIMARY KEY,
    channel TEXT NOT NULL REFERENCES channels(jid),
    starts_at INTEGER NOT NULL DEFAULT 0,
    requested_at INTEGER NOT NULL DEFAULT 0,
    event_id TEXT NOT NULL DEFAULT '',
    sync_action TEXT NOT NULL DEFAULT '',
    sync_at INTEGER,
    attempts INTEGER NOT NULL DEFAULT 0,
    revision INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS meetings_sync ON meetings(sync_at) WHERE sync_at IS NOT NULL;
CREATE TABLE IF NOT EXISTS meeting_messages (
    channel TEXT NOT NULL REFERENCES channels(jid),
    message_id TEXT NOT NULL,
    meeting_id INTEGER NOT NULL REFERENCES meetings(id),
    text TEXT NOT NULL,
    needs_time INTEGER NOT NULL DEFAULT 0,
    kind TEXT NOT NULL DEFAULT '',
    due_at INTEGER,
    expires_at INTEGER,
    retry_at INTEGER,
    attempts INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (channel, message_id)
);
CREATE INDEX IF NOT EXISTS meeting_messages_due ON meeting_messages(retry_at) WHERE retry_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS meeting_messages_by_meeting ON meeting_messages(meeting_id);
CREATE TABLE IF NOT EXISTS inbox_meeting_quotes (
    inbox_seq INTEGER PRIMARY KEY REFERENCES inbox(seq),
    meeting_id INTEGER NOT NULL REFERENCES meetings(id),
    needs_time INTEGER NOT NULL
);
`

const meetingDuration = 30 * time.Minute
const meetingAdvanceNotice = 10 * time.Minute

var ErrCalendarEventGone = errors.New("Google Calendar event was deleted")

type MeetingCalendar interface {
	Schedule(ctx context.Context, eventID string, start, end time.Time) (string, error)
	Unschedule(ctx context.Context, eventID string) error
}

var (
	createMeeting = regexp.MustCompile(`(?is)^(?:(?:please|can you|could you)\s+)?(?:schedule|scehdule|book|set up)\s+(?:(?:a|the)\s+)?(?:google meet(?: meeting)?|meeting)(?:\s+(.*))?$`)
	moveMeeting   = regexp.MustCompile(`(?is)^(?:please\s+)?(?:reschedule|move|change the time)(?:\s+(?:it|this|(?:the )?meeting))?(?:\s+(.*))?$`)
	holdMeeting   = regexp.MustCompile(`(?i)^(?:please )?(?:(?:hold|pause)(?: (?:it|this|(?:the )?meeting))?|put (?:it|this|(?:the )?meeting) on hold)(?: for now)?$`)
)

type meetingRequest struct {
	action, when string
	id, startsAt int64
	question     string
}

func requestedMeeting(body string, quote ReplyContext) meetingRequest {
	if len(body) > maxRequestBytes {
		return meetingRequest{}
	}
	body = strings.Trim(strings.TrimSpace(body), " .!?")
	if quote.MeetingID > 0 {
		if holdMeeting.MatchString(body) {
			return meetingRequest{action: "hold", id: quote.MeetingID}
		}
		if match := moveMeeting.FindStringSubmatch(body); match != nil {
			if _, namedTask := ExplicitTaskID(body); namedTask {
				return meetingRequest{}
			}
			return meetingRequest{action: "move", when: match[1], id: quote.MeetingID}
		}
	}
	if match := createMeeting.FindStringSubmatch(body); match != nil {
		first, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(match[1])), " ")
		if first != "reminder" {
			return meetingRequest{action: "create", when: match[1]}
		}
	}
	if quote.MeetingID > 0 && quote.MeetingNeedsTime {
		return meetingRequest{action: "move", when: body, id: quote.MeetingID}
	}
	return meetingRequest{}
}

func meetingTime(text string, received, defaultDay time.Time) (time.Time, error) {
	text = strings.TrimSpace(text)
	if instant, err := parseTime(text, received.Location()); err == nil {
		return instant, nil
	}
	text = strings.ToLower(strings.Join(strings.Fields(text), " "))
	for _, prefix := range []string{"to ", "for ", "at "} {
		text = strings.TrimPrefix(text, prefix)
	}
	day := defaultDay
	switch {
	case strings.HasPrefix(text, "tomorrow "):
		day = received.AddDate(0, 0, 1)
		text = strings.TrimPrefix(text, "tomorrow ")
	case strings.HasPrefix(text, "today "):
		day = received
		text = strings.TrimPrefix(text, "today ")
	}
	text = strings.TrimPrefix(text, "at ")
	if absolute, err := time.Parse(time.RFC3339, strings.ToUpper(text)); err == nil {
		return absolute, nil
	}
	if instant, err := parseTime(text, received.Location()); err == nil {
		return instant, nil
	}
	clock := strings.ReplaceAll(text, " ", "")
	for _, format := range []string{"3:04pm", "3pm", "15:04"} {
		if parsed, err := time.Parse(format, clock); err == nil {
			return parseTime(day.Format("2006-01-02")+" "+parsed.Format("15:04"), day.Location())
		}
	}
	return time.Time{}, ErrUnclear
}

func (s *Service) resolveMeetingTime(ctx context.Context, request meetingRequest, quote ReplyContext, received, now time.Time) (int64, string) {
	received = received.In(s.Location)
	defaultDay := received
	if original := time.Unix(quote.MeetingStartsAt, 0).In(s.Location); original.After(received) {
		defaultDay = original
	}
	at, err := meetingTime(request.when, received, defaultDay)
	unclear := strings.TrimSpace(strings.ToLower(request.when))
	if err != nil && unclear != "" && unclear != "to this time" && unclear != "this time" {
		if resolver, ok := s.AI.(scheduleResolver); ok {
			resolved, resolveErr := resolver.ResolveSchedule(ctx, OneTimeReminder, request.when, quote, received, s.Location.String())
			if resolveErr == nil {
				at, err = parseTime(resolved.RemindAt, s.Location)
				if resolved.MissingSchedule == "am_pm" || resolved.MissingSchedule == "day_and_am_pm" {
					return 0, "Did you mean AM or PM?"
				}
			}
		}
	}
	if err != nil {
		return 0, "When should the meeting start? Reply with a time like “tomorrow 1pm”."
	}
	if !at.After(now) {
		return 0, "That time has passed. Reply with a new start time for the meeting."
	}
	return at.Unix(), ""
}

func newCalendarEventID() string {
	var data [16]byte
	rand.Read(data[:])
	return hex.EncodeToString(data[:])
}

func (s *Service) applyMeeting(ctx context.Context, tx *sql.Tx, channel string, request meetingRequest, now int64) (string, string, error) {
	var eventID, priorAction string
	var priorStart int64
	if request.id == 0 {
		if err := tx.QueryRowContext(ctx, `INSERT INTO meetings (channel) VALUES (?) RETURNING id`, channel).Scan(&request.id); err != nil {
			return "", "", err
		}
	} else if err := tx.QueryRowContext(ctx, `SELECT event_id, sync_action, starts_at FROM meetings WHERE channel=? AND id=?`,
		channel, request.id).Scan(&eventID, &priorAction, &priorStart); err != nil {
		return "", "", err
	}
	if request.question != "" {
		id := s.Sender.NewMessageID()
		err := queueMeetingMessage(ctx, tx, channel, request.id, id, request.question, "clarification", true, nil, nil)
		return request.question, id, err
	}
	action := request.action
	if action == "hold" && eventID == "" {
		text := "The meeting is on hold. Reply with a new time when you’re ready."
		id := s.Sender.NewMessageID()
		err := queueMeetingMessage(ctx, tx, channel, request.id, id, text, "held", true, nil, nil)
		return text, id, err
	}
	if action == "move" && priorStart == 0 {
		action = "create"
	}
	if eventID == "" {
		eventID = newCalendarEventID()
	}
	if action == "hold" {
		request.startsAt = priorStart
	}
	if action == "hold" && priorAction == "hold" {
		return "", "", nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE meetings SET starts_at=?, requested_at=?, event_id=?,
		sync_action=?, sync_at=?, attempts=0, revision=revision+1 WHERE id=?`, request.startsAt, now, eventID, action, now, request.id); err != nil {
		return "", "", err
	}
	_, err := tx.ExecContext(ctx, `UPDATE meeting_messages SET retry_at=NULL
		WHERE meeting_id=? AND retry_at IS NOT NULL`, request.id)
	return "", "", err
}

func queueMeetingMessage(ctx context.Context, tx *sql.Tx, channel string, meetingID int64, id, text, kind string, needsTime bool, due, expires any) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO meeting_messages
		(channel, message_id, meeting_id, text, needs_time, kind, due_at, expires_at, retry_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, channel, id, meetingID, text, needsTime, kind, due, expires, due)
	return err
}

func (s *Service) syncMeeting(ctx context.Context) (bool, error) {
	var id, begins, requested, revision int64
	var channel, eventID, action string
	var attempts int
	now := time.Now().Unix()
	err := s.DB.QueryRowContext(ctx, `SELECT m.id, m.channel, m.event_id, m.starts_at, m.requested_at, m.sync_action, m.attempts, m.revision
		FROM meetings m JOIN channels c ON c.jid=m.channel WHERE m.sync_at<=? AND c.approved=1 AND c.present=1
		AND (SELECT value FROM settings WHERE name='paused')=0 ORDER BY m.sync_at, m.id LIMIT 1`, now).
		Scan(&id, &channel, &eventID, &begins, &requested, &action, &attempts, &revision)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var join string
	start := time.Unix(begins, 0).In(s.Location)
	end := start.Add(meetingDuration)
	switch {
	case action == "hold":
		err = s.Calendar.Unschedule(ctx, eventID)
	case now >= end.Unix():
		err = errors.New("the meeting time has passed")
		attempts = 7
	default:
		join, err = s.Calendar.Schedule(ctx, eventID, start, end)
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	now = time.Now().Unix()
	tx, txErr := s.DB.BeginTx(ctx, nil)
	if txErr != nil {
		return false, txErr
	}
	defer tx.Rollback()
	var stillCurrent bool
	if checkErr := tx.QueryRowContext(ctx, `SELECT revision=? FROM meetings WHERE id=?`, revision, id).Scan(&stillCurrent); checkErr != nil {
		return false, checkErr
	}
	if !stillCurrent {
		// A newer request will bring the calendar up to date using the same event ID.
		return true, nil
	}
	switch {
	case errors.Is(err, ErrCalendarEventGone) && attempts < 7:
		_, err = tx.ExecContext(ctx, `UPDATE meetings SET event_id=?, attempts=attempts+1, sync_at=? WHERE id=?`,
			newCalendarEventID(), now+2, id)
		if err != nil {
			return false, err
		}
		return true, tx.Commit()
	case (err != nil || action != "hold" && join == "") && attempts < 7:
		retry := int64(2)
		if err != nil {
			retry <<= min(attempts, 4)
			s.Log.Warn("Google Calendar meeting will be retried", "error", err)
		}
		_, err = tx.ExecContext(ctx, `UPDATE meetings SET attempts=attempts+1, sync_at=? WHERE id=?`,
			now+retry, id)
		if err != nil {
			return false, err
		}
		return true, tx.Commit()
	}
	if action == "hold" && err == nil {
		eventID = ""
	}
	if _, dbErr := tx.ExecContext(ctx, `UPDATE meetings SET event_id=?, sync_action='', sync_at=NULL WHERE id=?`, eventID, id); dbErr != nil {
		return false, dbErr
	}
	switch {
	case action == "hold" && err == nil:
		err = queueMeetingMessage(ctx, tx, channel, id, s.Sender.NewMessageID(),
			"Meeting on hold. Reply with a new time when you’re ready.", "held", true, now, nil)
	case action == "hold":
		err = queueMeetingMessage(ctx, tx, channel, id, s.Sender.NewMessageID(),
			"I couldn’t confirm the hold in Google Calendar. Reply “hold it for now” to try again.", "error", false, now, nil)
	case err != nil || join == "":
		err = queueMeetingMessage(ctx, tx, channel, id, s.Sender.NewMessageID(),
			"I couldn’t confirm the Google Meet. Reply with a new time to try again.", "error", true, now, nil)
	default:
		err = s.queueMeetingSchedule(ctx, tx, channel, id, action, start, end, join, requested, now)
	}
	if err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func (s *Service) queueMeetingSchedule(ctx context.Context, tx *sql.Tx, channel string, id int64, action string,
	start, end time.Time, join string, requested, now int64) error {
	label := "Google Meet scheduled"
	if action == "move" {
		label = "Google Meet rescheduled"
	}
	when := start.Format("Mon, Jan 2 at 3:04 PM MST")
	details := fmt.Sprintf("%s for %s (%d minutes).\nJoin: %s\nReply here to reschedule or put it on hold.",
		label, when, int(meetingDuration.Minutes()), join)
	if err := queueMeetingMessage(ctx, tx, channel, id, s.Sender.NewMessageID(), details, "confirmation", false, now, end.Unix()); err != nil {
		return err
	}
	advance := start.Add(-meetingAdvanceNotice).Unix()
	if advance >= requested && now < start.Unix() {
		text := fmt.Sprintf("Google Meet starts at %s.\nJoin: %s", start.Format("3:04 PM MST"), join)
		if err := queueMeetingMessage(ctx, tx, channel, id, s.Sender.NewMessageID(), text, "advance", false, advance, start.Unix()); err != nil {
			return err
		}
	}
	return queueMeetingMessage(ctx, tx, channel, id, s.Sender.NewMessageID(),
		"Google Meet is starting now.\nJoin: "+join, "start", false, start.Unix(), end.Unix())
}

func (s *Service) sendMeetingMessage(ctx context.Context) (bool, error) {
	s.sends.Lock()
	defer s.sends.Unlock()
	var channel, id, text string
	var attempts int
	now := time.Now().Unix()
	err := s.DB.QueryRowContext(ctx, `SELECT m.channel, m.message_id, m.text, m.attempts
		FROM meeting_messages m JOIN channels c ON c.jid=m.channel
		WHERE m.retry_at<=? AND (m.expires_at IS NULL OR m.expires_at>?) AND c.approved=1 AND c.present=1
		AND (SELECT value FROM settings WHERE name='paused')=0 ORDER BY m.retry_at, m.rowid LIMIT 1`, now, now).
		Scan(&channel, &id, &text, &attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var retry any
	if !s.deliver(ctx, channel, id, text, nil) {
		retry = nextAttempt(attempts)
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	_, err = s.DB.ExecContext(ctx, `UPDATE meeting_messages SET retry_at=?, attempts=attempts+1
		WHERE channel=? AND message_id=?`, retry, channel, id)
	return true, err
}

type MeetingReminder struct {
	Group           string
	DueAt, StartsAt int64
}

func (s *Service) MeetingReminders(ctx context.Context) ([]MeetingReminder, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT COALESCE(NULLIF(c.name,''), c.jid), o.due_at, m.starts_at
		FROM meeting_messages o JOIN meetings m ON m.id=o.meeting_id JOIN channels c ON c.jid=m.channel
		WHERE o.retry_at IS NOT NULL AND o.expires_at>? AND o.kind IN ('advance','start') AND c.approved=1 AND c.present=1
		ORDER BY o.due_at, m.id LIMIT 100`, time.Now().Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var reminders []MeetingReminder
	for rows.Next() {
		var reminder MeetingReminder
		if err := rows.Scan(&reminder.Group, &reminder.DueAt, &reminder.StartsAt); err != nil {
			return nil, err
		}
		reminders = append(reminders, reminder)
	}
	return reminders, rows.Err()
}
