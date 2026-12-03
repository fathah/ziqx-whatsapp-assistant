package group

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

const taskCompletionSchema = `
CREATE TABLE IF NOT EXISTS task_messages (
    channel TEXT NOT NULL,
    message_id TEXT NOT NULL,
    task_id INTEGER NOT NULL,
    reminder INTEGER NOT NULL,
    PRIMARY KEY (channel, message_id),
    FOREIGN KEY (channel, task_id) REFERENCES tasks(channel, id)
);
INSERT OR IGNORE INTO task_messages (channel, message_id, task_id, reminder)
    SELECT channel, message_id, task_id, 1 FROM reminders WHERE task_id IS NOT NULL AND due_at<=sent_at;
CREATE TABLE IF NOT EXISTS task_completion_events (
    inbox_seq INTEGER PRIMARY KEY REFERENCES inbox(seq),
    task_id INTEGER NOT NULL,
    sender_alt TEXT NOT NULL
);
`

type TaskCompletion struct {
	Channel, Sender, SenderAlt, ID, TargetID string
	Time                                     time.Time
	Reaction                                 bool
}

func linkTaskReply(ctx context.Context, tx *sql.Tx, channel, messageID string, taskID int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO task_messages (channel, message_id, task_id, reminder) VALUES (?, ?, ?, 0)`,
		channel, messageID, taskID)
	return err
}

func taskIDForMessage(ctx context.Context, tx *sql.Tx, channel, messageID string, reaction bool) (int64, error) {
	var taskID int64
	err := tx.QueryRowContext(ctx, `SELECT task_id FROM task_messages
		WHERE channel=? AND message_id=? AND (reminder=1 OR ?=0)`, channel, messageID, reaction).Scan(&taskID)
	return taskID, err
}

// EnqueueTaskCompletion resolves the WhatsApp message ID using the bot's own outbound records.
func (s *Service) EnqueueTaskCompletion(ctx context.Context, event TaskCompletion) (bool, error) {
	now := time.Now()
	if event.Channel == "" || event.Sender == "" || event.ID == "" || event.TargetID == "" ||
		event.Time.Before(now.Add(-24*time.Hour)) || event.Time.After(now.Add(2*time.Minute)) {
		return false, nil
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	taskID, err := taskIDForMessage(ctx, tx, event.Channel, event.TargetID, event.Reaction)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var seq int64
	err = tx.QueryRowContext(ctx, `INSERT INTO inbox (channel, sender, message_id, body, memory, context_text, assignees, received_at)
		SELECT jid, ?, ?, '', '', '', '[]', ? FROM channels
		WHERE jid=? AND personal=0 AND approved=1 AND present=1 AND approved_since<=?
		ON CONFLICT(channel, sender, message_id) DO NOTHING RETURNING seq`,
		event.Sender, event.ID, event.Time.Unix(), event.Channel, event.Time.Unix()).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil {
		return true, err
	}
	if err := s.observePerson(ctx, tx, event.Sender, event.SenderAlt); err != nil {
		return true, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO task_completion_events (inbox_seq, task_id, sender_alt) VALUES (?, ?, ?)`,
		seq, taskID, event.SenderAlt); err != nil {
		return true, err
	}
	return true, tx.Commit()
}

func (s *Service) completeFromTaskMessage(ctx context.Context, tx *sql.Tx, channel, sender, senderAlt string, taskID, now int64) (string, error) {
	var assigned string
	err := tx.QueryRowContext(ctx, `SELECT assignees FROM tasks WHERE channel=? AND id=? AND completed_at IS NULL`, channel, taskID).Scan(&assigned)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var assignees []string
	if err := json.Unmarshal([]byte(assigned), &assignees); err != nil {
		return "", err
	}
	if len(assignees) > 0 && !slices.Contains(assignees, sender) && (senderAlt == "" || !slices.Contains(assignees, senderAlt)) {
		return "", nil
	}
	return completeTask(ctx, tx, channel, taskID, now)
}

func completeTask(ctx context.Context, tx *sql.Tx, channel string, taskID, now int64) (string, error) {
	result, err := tx.ExecContext(ctx, `UPDATE tasks SET completed_at=? WHERE channel=? AND id=? AND completed_at IS NULL`,
		now, channel, taskID)
	if err != nil {
		return "", err
	}
	count, err := result.RowsAffected()
	if count == 0 || err != nil {
		return fmt.Sprintf("No open task #%d in this group.", taskID), err
	}
	_, err = tx.ExecContext(ctx, `UPDATE reminders SET cancelled_at=?, retry_at=NULL WHERE channel=? AND task_id=?`, now, channel, taskID)
	return fmt.Sprintf("Nice, marked #%d done.", taskID), err
}
