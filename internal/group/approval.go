package group

import (
	"context"
	"errors"
)

var ErrUnknownGroup = errors.New("group is unavailable")

type Channel struct {
	JID, Name         string
	Approved, Present bool
}

func (s *Service) ObserveGroup(ctx context.Context, jid, name string, present bool) error {
	_, err := s.DB.ExecContext(ctx, `
		INSERT INTO channels (jid, name, present) VALUES (?, ?, ?)
		ON CONFLICT(jid) DO UPDATE SET name=COALESCE(NULLIF(excluded.name,''),channels.name), present=excluded.present,
			approved=CASE WHEN excluded.present=0 THEN 0 ELSE channels.approved END`, jid, name, present)
	return err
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
	result, err := tx.ExecContext(ctx, `UPDATE channels SET approved=? WHERE jid=? AND personal=0 AND (present=1 OR ?=0)`, approved, jid, approved)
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
		_, err = tx.ExecContext(ctx, `UPDATE inbox SET body=NULL, reply=NULL, retry_at=NULL
			WHERE channel=? AND (body IS NOT NULL OR reply IS NOT NULL)`, jid)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}
