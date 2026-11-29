package group

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const authReplySchema = `
CREATE TABLE IF NOT EXISTS auth_replies (
    inbound_id TEXT PRIMARY KEY,
    channel TEXT,
    reply TEXT,
    reply_id TEXT,
    expires_at INTEGER NOT NULL,
    retry_at INTEGER,
    attempts INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS auth_replies_pending ON auth_replies (retry_at) WHERE reply IS NOT NULL;
`

func (s *Service) HasAuthReply(ctx context.Context, inboundID string) (bool, error) {
	var exists bool
	err := s.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM auth_replies WHERE inbound_id=?)`, inboundID).Scan(&exists)
	return exists, err
}

func (s *Service) QueueAuthReply(ctx context.Context, inboundID, channel, text string, expires time.Time) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO auth_replies (inbound_id, channel, reply, reply_id, expires_at, retry_at)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(inbound_id) DO NOTHING`,
		inboundID, channel, text, s.Sender.NewMessageID(), expires.Unix(), time.Now().Unix())
	return err
}

func (s *Service) sendAuthReply(ctx context.Context) (bool, error) {
	s.sends.Lock()
	defer s.sends.Unlock()
	var inboundID, channel, text, replyID string
	var expires int64
	var attempts int
	now := time.Now().Unix()
	err := s.DB.QueryRowContext(ctx, `SELECT inbound_id, channel, reply, reply_id, expires_at, attempts FROM auth_replies
		WHERE reply IS NOT NULL AND retry_at<=? AND expires_at>?
		AND (SELECT value FROM settings WHERE name='paused')=0
		ORDER BY retry_at, inbound_id LIMIT 1`, now, now).Scan(&inboundID, &channel, &text, &replyID, &expires, &attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	replyCtx, cancel := context.WithDeadline(ctx, time.Unix(expires, 0))
	defer cancel()
	if replyCtx.Err() == nil && s.deliver(replyCtx, channel, replyID, text, nil) {
		_, err = s.DB.ExecContext(ctx, `UPDATE auth_replies SET channel=NULL, reply=NULL, reply_id=NULL, retry_at=NULL WHERE inbound_id=?`, inboundID)
	} else if ctx.Err() == nil {
		_, err = s.DB.ExecContext(ctx, `UPDATE auth_replies SET attempts=attempts+1, retry_at=? WHERE inbound_id=?`, nextAttempt(attempts), inboundID)
	}
	return true, err
}

func (s *Service) CleanupAuthReplies(ctx context.Context) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM auth_replies WHERE expires_at<=?`, time.Now().Unix())
	return err
}
