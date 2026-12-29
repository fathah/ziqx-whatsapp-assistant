package group

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

var ErrUnknownGroup = errors.New("group is unavailable")

type Channel struct {
	JID, Name         string
	Approved, Present bool
}

func (s *Service) ObserveGroup(ctx context.Context, jid, name string, present bool) error {
	if !present {
		s.sends.Lock()
		defer s.sends.Unlock()
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `
		INSERT INTO channels (jid, name, present) VALUES (?, ?, ?)
		ON CONFLICT(jid) DO UPDATE SET name=COALESCE(NULLIF(excluded.name,''),channels.name), present=excluded.present,
			approved=CASE WHEN excluded.present=0 THEN 0 ELSE channels.approved END`, jid, name, present)
	if err != nil {
		return err
	}
	if !present {
		if err := clearPending(ctx, tx, jid); err != nil {
			return err
		}
	}
	return tx.Commit()
}

var ErrWrongAccount = errors.New("the linked account does not match the assistant account")

func (s *Service) BindAccount(ctx context.Context, phone string) error {
	if phone == "" || phone == s.VerificationPhone {
		return ErrWrongAccount
	}
	if _, err := s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO assistant_identity (id,phone) VALUES (1,?)`, phone); err != nil {
		return err
	}
	var existing string
	if err := s.DB.QueryRowContext(ctx, `SELECT phone FROM assistant_identity WHERE id=1`).Scan(&existing); err != nil {
		return err
	}
	if existing != phone {
		return ErrWrongAccount
	}
	return nil
}

func (s *Service) Channels(ctx context.Context) ([]Channel, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT jid, name, approved, present FROM channels WHERE personal=0 ORDER BY present DESC, approved, name, jid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var channels []Channel
	for rows.Next() {
		var channel Channel
		if err := rows.Scan(&channel.JID, &channel.Name, &channel.Approved, &channel.Present); err != nil {
			return nil, err
		}
		channels = append(channels, channel)
	}
	return channels, rows.Err()
}

func (s *Service) SetApproval(ctx context.Context, jid string, approved bool) error {
	s.sends.Lock()
	defer s.sends.Unlock()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE channels SET approved=?, approved_since=CASE WHEN approved=0 AND ? THEN ? ELSE approved_since END
		WHERE jid=? AND personal=0 AND (present=1 OR ?=0)`, approved, approved, time.Now().Unix(), jid, approved)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrUnknownGroup
	}
	if !approved {
		if err := clearPending(ctx, tx, jid); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func clearPending(ctx context.Context, tx *sql.Tx, jid string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE client_history SET status='manual' WHERE status='pending'
		AND draft_seq IN (SELECT seq FROM inbox WHERE channel=?)`, jid); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM inbox_client_forwards WHERE inbox_seq IN
		(SELECT seq FROM inbox WHERE channel=?)`, jid); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE client_replies SET text=NULL, attachment=NULL, retry_at=NULL
		WHERE retry_at IS NOT NULL AND draft_seq IN (SELECT seq FROM inbox WHERE channel=?)`, jid); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE client_drafts SET status=CASE WHEN status='sent' THEN 'closed' ELSE 'cancelled' END,retry_at=NULL
		WHERE status IN ('pending','queued','sent') AND inbox_seq IN (SELECT seq FROM inbox WHERE channel=?)`, jid); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE inbox_schedule_drafts SET draft='' WHERE draft<>'' AND inbox_seq IN
		(SELECT seq FROM inbox WHERE channel=?)`, jid); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM inbox_bot_quotes WHERE inbox_seq IN
		(SELECT seq FROM inbox WHERE channel=? AND body IS NOT NULL)`, jid); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM inbox_reply_chains WHERE inbox_seq IN
		(SELECT seq FROM inbox WHERE channel=? AND body IS NOT NULL)`, jid); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM inbox_task_quotes WHERE inbox_seq IN
		(SELECT seq FROM inbox WHERE channel=? AND body IS NOT NULL)`, jid); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM task_completion_events WHERE inbox_seq IN
		(SELECT seq FROM inbox WHERE channel=? AND body IS NOT NULL)`, jid); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM inbox_meeting_quotes WHERE inbox_seq IN
		(SELECT seq FROM inbox WHERE channel=? AND body IS NOT NULL)`, jid); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE inbox SET body=NULL, reply=NULL, retry_at=NULL
		WHERE channel=? AND (body IS NOT NULL OR reply IS NOT NULL)`, jid)
	return err
}
