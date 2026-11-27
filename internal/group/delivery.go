package group

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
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

func (s *Service) scope(args ...any) (string, []any) {
	if len(s.Allowed) == 0 {
		return "", args
	}
	var params []string
	for channel := range s.Allowed {
		params = append(params, "?")
		args = append(args, channel)
	}
	return " AND channel IN (" + strings.Join(params, ",") + ")", args
}

func (s *Service) sendReminder(ctx context.Context) (bool, error) {
	s.sends.Lock()
	defer s.sends.Unlock()
	var channel, title, messageID, day, clock, zone, assigned string
	var payment bool
	var id int64
	var taskID sql.NullInt64
	var attempts int
	scope, args := s.scope(time.Now().Unix())
	err := s.DB.QueryRowContext(ctx, `SELECT channel, id, task_id, title, message_id, attempts, annual_day, annual_time, timezone, assignees, payment
		FROM reminders WHERE cancelled_at IS NULL AND retry_at<=?
		AND (SELECT value FROM settings WHERE name='paused')=0`+scope+
		` ORDER BY retry_at, channel, id LIMIT 1`, args...).Scan(&channel, &id, &taskID, &title, &messageID, &attempts, &day, &clock, &zone, &assigned, &payment)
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
	label := fmt.Sprintf("reminder #%d", id)
	if taskID.Valid {
		label = fmt.Sprintf("task #%d", taskID.Int64)
	}
	text := fmt.Sprintf("Hey, quick reminder about %s (%s).", title, label)
	if len(mentions) > 0 && payment {
		text = fmt.Sprintf("Hey, did you pay this yet? %s (%s)", title, label)
	} else if len(mentions) > 0 {
		text = fmt.Sprintf("Hey, is this done yet? %s (%s)", title, label)
	}
	sent := s.deliver(ctx, channel, messageID, text, mentions)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	switch {
	case !sent:
		_, err = s.DB.ExecContext(ctx, `UPDATE reminders SET attempts=attempts+1, retry_at=? WHERE channel=? AND id=?`,
			nextAttempt(attempts), channel, id)
	case day != "":
		_, err = s.DB.ExecContext(ctx, `UPDATE reminders SET sent_at=?, due_at=?, retry_at=?, message_id=?, attempts=0 WHERE channel=? AND id=?`,
			time.Now().Unix(), next.Unix(), next.Unix(), s.Sender.NewMessageID(), channel, id)
	default:
		_, err = s.DB.ExecContext(ctx, `UPDATE reminders SET sent_at=?, retry_at=NULL WHERE channel=? AND id=?`,
			time.Now().Unix(), channel, id)
	}
	return true, err
}

func (s *Service) sendReply(ctx context.Context) (bool, error) {
	s.sends.Lock()
	defer s.sends.Unlock()
	var seq int64
	var attempts int
	var channel, reply, messageID string
	scope, args := s.scope(time.Now().Unix())
	err := s.DB.QueryRowContext(ctx, `SELECT seq, channel, reply, reply_id, attempts FROM inbox
		WHERE reply IS NOT NULL AND retry_at<=? AND (SELECT value FROM settings WHERE name='paused')=0`+
		scope+` ORDER BY retry_at, seq LIMIT 1`, args...).Scan(&seq, &channel, &reply, &messageID, &attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	sent := s.deliver(ctx, channel, messageID, reply, nil)
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if sent {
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
