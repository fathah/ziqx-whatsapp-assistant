package group

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

func (s *Service) Reminders(ctx context.Context) error {
	for i := 0; i < 10 && ctx.Err() == nil && s.Sender.Ready(); i++ {
		more, err := s.sendReminder(ctx)
		if err != nil || !more {
			return err
		}
	}
	return ctx.Err()
}

func (s *Service) sendReminder(ctx context.Context) (bool, error) {
	s.sends.Lock()
	defer s.sends.Unlock()
	var channel, title, messageID, day, clock, zone, assigned string
	var payment, wasSent bool
	var id int64
	var taskID sql.NullInt64
	var attempts, priority int
	now := time.Now().Unix()
	err := s.DB.QueryRowContext(ctx, `SELECT r.channel, r.id, r.task_id, r.title, r.message_id, r.attempts,
		r.annual_day, r.annual_time, r.timezone, r.assignees, r.payment, r.sent_at IS NOT NULL, COALESCE(t.priority,0)
		FROM reminders r LEFT JOIN tasks t ON t.channel=r.channel AND t.id=r.task_id
		WHERE r.cancelled_at IS NULL AND r.retry_at<=? AND t.completed_at IS NULL
		AND (SELECT value FROM settings WHERE name='paused')=0
		AND r.channel IN (SELECT jid FROM channels WHERE approved=1 AND present=1 AND personal=0)
		ORDER BY r.retry_at, r.channel, r.id LIMIT 1`, now).
		Scan(&channel, &id, &taskID, &title, &messageID, &attempts, &day, &clock, &zone, &assigned, &payment, &wasSent, &priority)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var next time.Time
	if day != "" {
		location, err := time.LoadLocation(zone)
		if err != nil {
			return false, err
		}
		next, err = NextAnnual(time.Now(), location, day, clock)
		if err != nil {
			return false, err
		}
	}
	var mentions []string
	if err := json.Unmarshal([]byte(assigned), &mentions); err != nil {
		return false, err
	}
	greeting := "Hey"
	if audience, err := savedAudience(ctx, s.DB, mentions); err != nil {
		return false, err
	} else if audience != "" {
		greeting += " " + audience
	}
	label := fmt.Sprintf("reminder #%d", id)
	if taskID.Valid {
		label = fmt.Sprintf("task #%d", taskID.Int64)
	}
	var text string
	switch {
	case len(mentions) == 0 && taskID.Valid && wasSent:
		text = fmt.Sprintf("Hey everyone, is this done yet? %s (%s)", title, label)
	case len(mentions) == 0:
		text = fmt.Sprintf("Hey everyone, quick reminder about %s (%s).", title, label)
	case payment:
		text = fmt.Sprintf("%s, did you pay this yet? %s (%s)", greeting, title, label)
	case taskID.Valid:
		text = fmt.Sprintf("%s, is this done yet? %s (%s)", greeting, title, label)
	default:
		text = fmt.Sprintf("%s, quick reminder about %s (%s).", greeting, title, label)
	}
	if taskID.Valid {
		// Save the link before sending so a quick reaction or a retried send resolves to the same task.
		if _, err := s.DB.ExecContext(ctx, `INSERT INTO task_messages (channel, message_id, task_id, reminder)
			VALUES (?, ?, ?, 1) ON CONFLICT(channel, message_id) DO NOTHING`, channel, messageID, taskID.Int64); err != nil {
			return false, err
		}
		text += "\nReply “done” or react ✅ when it’s finished."
	}
	sent := s.deliver(ctx, channel, messageID, text, mentions)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	sentAt := time.Now()
	if hours := followUpHours(priority); hours > 0 && sent {
		next = sentAt.Add(time.Duration(hours) * time.Hour)
	}
	switch {
	case !sent:
		_, err = s.DB.ExecContext(ctx, `UPDATE reminders SET attempts=attempts+1, retry_at=? WHERE channel=? AND id=?`,
			nextAttempt(attempts), channel, id)
	case !next.IsZero():
		_, err = s.DB.ExecContext(ctx, `UPDATE reminders SET sent_at=?, due_at=?, retry_at=?, message_id=?, attempts=0 WHERE channel=? AND id=?`,
			sentAt.Unix(), next.Unix(), next.Unix(), s.Sender.NewMessageID(), channel, id)
	default:
		_, err = s.DB.ExecContext(ctx, `UPDATE reminders SET sent_at=?, retry_at=NULL WHERE channel=? AND id=?`,
			sentAt.Unix(), channel, id)
	}
	return true, err
}

func (s *Service) sendReply(ctx context.Context) (bool, error) {
	s.sends.Lock()
	defer s.sends.Unlock()
	var seq int64
	var attempts int
	var channel, reply, messageID string
	var original Message
	var draft bool
	now := time.Now().Unix()
	err := s.DB.QueryRowContext(ctx, `SELECT seq, channel, reply, reply_id, attempts, message_id, sender, memory,
		EXISTS (SELECT 1 FROM client_drafts WHERE inbox_seq=inbox.seq) FROM inbox
		WHERE reply IS NOT NULL AND retry_at<=? AND (SELECT value FROM settings WHERE name='paused')=0
		AND channel IN (SELECT jid FROM channels WHERE approved=1 AND present=1)
		ORDER BY retry_at, seq LIMIT 1`, now).Scan(&seq, &channel, &reply, &messageID, &attempts,
		&original.ID, &original.Sender, &original.Original, &draft)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var sent bool
	if draft {
		replyCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		sent = s.Sender.SendReply(replyCtx, channel, messageID, reply, original) == nil
	} else {
		sent = s.deliver(ctx, channel, messageID, reply, nil)
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if sent {
		if personJID(channel) != "" {
			return true, s.finishPrivateReply(ctx, seq, channel, messageID, reply)
		}
		_, err = s.DB.ExecContext(ctx, `UPDATE inbox SET reply=NULL, retry_at=NULL WHERE seq=?`, seq)
	} else {
		_, err = s.DB.ExecContext(ctx, `UPDATE inbox SET attempts=attempts+1, retry_at=? WHERE seq=?`, nextAttempt(attempts), seq)
	}
	return true, err
}

func (s *Service) deliver(ctx context.Context, channel, id, text string, mentions []string) bool {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	if err := s.Sender.Send(ctx, channel, id, text, mentions); err != nil {
		s.Log.Warn("WhatsApp group message will be retried", "error", err)
		return false
	}
	return true
}

func nextAttempt(attempts int) int64 {
	delay := 15 * time.Second << min(attempts, 6)
	return time.Now().Add(min(delay, 15*time.Minute)).Unix()
}
