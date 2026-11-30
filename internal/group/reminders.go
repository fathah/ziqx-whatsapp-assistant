package group

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

type Reminder struct {
	Channel, Title, AnnualDay, AnnualTime string
	ID, DueAt                             int64
	TaskID                                sql.NullInt64
	Assignees                             string
	Payment                               bool
	FollowUpHours                         int
}

func followUpHours(priority int) int {
	switch priority {
	case 1:
		return 1
	case 2:
		return 6
	case 3:
		return 12
	case 4, 5:
		return 24
	default:
		return 0
	}
}

func (s *Service) putReminder(ctx context.Context, tx *sql.Tx, channel string, item Reminder) (int64, error) {
	var id int64
	err := tx.QueryRowContext(ctx, `UPDATE channels SET next_reminder=next_reminder+1 WHERE jid=? RETURNING next_reminder-1`, channel).Scan(&id)
	if err != nil {
		return 0, err
	}
	err = tx.QueryRowContext(ctx, `
		INSERT INTO reminders (channel, id, task_id, title, due_at, annual_day, annual_time, timezone, assignees, payment, message_id, retry_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(channel, task_id) DO UPDATE SET due_at=excluded.due_at, title=excluded.title,
			assignees=excluded.assignees, payment=excluded.payment,
			message_id=excluded.message_id, retry_at=excluded.retry_at, cancelled_at=NULL, sent_at=NULL, attempts=0
		RETURNING id`, channel, id, item.TaskID, item.Title, item.DueAt, item.AnnualDay, item.AnnualTime, s.Location.String(), item.Assignees, item.Payment, s.Sender.NewMessageID(), item.DueAt).Scan(&id)
	return id, err
}

func (s *Service) ReminderList(ctx context.Context) ([]Reminder, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT r.channel, r.id, r.task_id, r.title, r.due_at, r.annual_day, r.annual_time, COALESCE(t.priority,0)
		FROM reminders r LEFT JOIN tasks t ON t.channel=r.channel AND t.id=r.task_id
		WHERE r.cancelled_at IS NULL AND r.retry_at IS NOT NULL ORDER BY r.due_at LIMIT 100`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Reminder
	for rows.Next() {
		var reminder Reminder
		var priority int
		if err := rows.Scan(&reminder.Channel, &reminder.ID, &reminder.TaskID, &reminder.Title,
			&reminder.DueAt, &reminder.AnnualDay, &reminder.AnnualTime, &priority); err != nil {
			return nil, err
		}
		reminder.FollowUpHours = followUpHours(priority)
		out = append(out, reminder)
	}
	return out, rows.Err()
}

func (s *Service) listReminders(ctx context.Context, tx *sql.Tx, channel string) (string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, task_id, title, due_at, annual_day
		FROM reminders WHERE channel=? AND cancelled_at IS NULL AND retry_at IS NOT NULL ORDER BY due_at LIMIT 15`, channel)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var reminder Reminder
		if err := rows.Scan(&reminder.ID, &reminder.TaskID, &reminder.Title, &reminder.DueAt, &reminder.AnnualDay); err != nil {
			return "", err
		}
		label := fmt.Sprintf("Reminder #%d", reminder.ID)
		if reminder.TaskID.Valid {
			label = fmt.Sprintf("Task #%d", reminder.TaskID.Int64)
		}
		if reminder.AnnualDay != "" {
			label += " (yearly)"
		}
		lines = append(lines, fmt.Sprintf("%s · %s%s", label, reminder.Title, s.reminderText(reminder.DueAt)))
	}
	if len(lines) == 0 {
		return "Nothing scheduled right now.", rows.Err()
	}
	return strings.Join(lines, "\n"), rows.Err()
}
