package group

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Client conversations are separate from assistant memory. Only the routing
// queue holds media payloads. The panel keeps captions and attachment types.
const clientHistorySchema = `
CREATE TABLE IF NOT EXISTS client_history (
    id INTEGER PRIMARY KEY,
    client_id INTEGER NOT NULL REFERENCES clients(id),
    message_id TEXT NOT NULL,
    at INTEGER NOT NULL,
    body TEXT NOT NULL,
    media TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL CHECK(status IN ('sent','received','pending','forwarded','manual','handled')),
    draft_seq INTEGER REFERENCES client_drafts(inbox_seq),
    UNIQUE(client_id,message_id)
);
CREATE INDEX IF NOT EXISTS client_history_time ON client_history(client_id,at DESC,id DESC);
CREATE INDEX IF NOT EXISTS client_history_manual ON client_history(client_id) WHERE status='manual';
CREATE INDEX IF NOT EXISTS client_history_pending ON client_history(draft_seq,message_id) WHERE status='pending';

INSERT OR IGNORE INTO client_history(client_id,message_id,at,body,status,draft_seq)
    SELECT c.id,d.send_id,l.sent_at,d.message,'sent',l.draft_seq
    FROM client_deliveries l JOIN client_drafts d ON d.inbox_seq=l.draft_seq
    JOIN clients c ON c.id=json_extract(d.choices,'$[0].ID')
    WHERE NOT EXISTS(SELECT 1 FROM settings WHERE name='client_history_backfilled')
    ORDER BY l.rowid;
INSERT OR IGNORE INTO settings(name,value) VALUES ('client_history_backfilled',1);
`

const ClientHistoryPageSize = 50

type ClientHistoryEntry struct {
	ID, At                     int64
	Text, Media, Status, Group string
}

var ErrUnknownClientReply = errors.New("This reply is unavailable for manual handling.")

func (s *Service) ClientHistory(ctx context.Context, clientID, before int64, manualOnly bool) ([]ClientHistoryEntry, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT h.id,h.at,h.body,h.media,h.status,COALESCE(NULLIF(c.name,''),c.jid,'')
		FROM client_history h LEFT JOIN inbox i ON i.seq=h.draft_seq LEFT JOIN channels c ON c.jid=i.channel
		WHERE h.client_id=?1 AND (NOT ?2 OR h.status='manual')
		AND (?3=0 OR (h.at,h.id)<(SELECT at,id FROM client_history WHERE id=?3 AND client_id=?1))
		ORDER BY h.at DESC,h.id DESC LIMIT ?4`, clientID, manualOnly, before, ClientHistoryPageSize+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []ClientHistoryEntry
	for rows.Next() {
		var e ClientHistoryEntry
		if err := rows.Scan(&e.ID, &e.At, &e.Text, &e.Media, &e.Status, &e.Group); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, rows.Err()
}

func (s *Service) SetClientReplyHandled(ctx context.Context, clientID, entryID int64, handled bool) error {
	status := "manual"
	if handled {
		status = "handled"
	}
	result, err := s.DB.ExecContext(ctx, `UPDATE client_history SET status=? WHERE id=? AND client_id=? AND status IN ('manual','handled')`, status, entryID, clientID)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return ErrUnknownClientReply
	}
	return err
}

// Resolve a private WhatsApp identity before saving anything. Number changes
// never move a saved conversation to a different client.
func (s *Service) recordPrivateMessage(ctx context.Context, tx *sql.Tx, m Message, live bool) (bool, error) {
	historyOnly := m.HistoryOnly || m.FromMe
	phone, err := s.privateSenderPhone(ctx, tx, m)
	if err != nil || phone == "" {
		return historyOnly, err
	}
	body := m.Original
	if body == "" {
		body = m.Body
	}
	if m.ClientMedia == "" && len(m.ClientAttachment) != 0 {
		m.ClientMedia = "Attachment"
	}
	if strings.TrimSpace(body) == "" && m.ClientMedia == "" {
		return historyOnly, nil
	}
	var clientID int64
	err = tx.QueryRowContext(ctx, `SELECT id FROM clients WHERE whatsapp=?`, phone).Scan(&clientID)
	if errors.Is(err, sql.ErrNoRows) {
		return historyOnly, nil
	}
	if err != nil {
		return false, err
	}

	status := "received"
	switch {
	case m.FromMe:
		status = "sent"
	case historyOnly || m.RequireBotReply || m.ReplyTo != "" || !live:
		status = "manual"
	}
	var entry int64
	err = tx.QueryRowContext(ctx, `INSERT INTO client_history(client_id,message_id,at,body,media,status)
		VALUES(?,?,?,?,?,?) ON CONFLICT(client_id,message_id) DO NOTHING RETURNING id`,
		clientID, m.ID, m.Time.Unix(), body, m.ClientMedia, status).Scan(&entry)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil
	}
	if err != nil || historyOnly || !live {
		return true, err
	}
	if m.ReplyTo == "" && !m.RequireBotReply {
		return false, nil
	}
	handled, err := s.queueClientReply(ctx, tx, m, phone, entry, body)
	if err == nil && !handled {
		// A reply to a normal assistant conversation follows the usual
		// command path. A reply to an untracked private message needs review.
		var assistantReply bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM inbox WHERE channel=? AND reply_id=? AND answer_text IS NOT NULL)`, m.Channel, m.ReplyTo).Scan(&assistantReply)
		if err != nil {
			return false, err
		}
		if (!assistantReply && m.RequireBotReply) || len(m.ClientAttachment) > 0 {
			return true, nil
		}
		_, err = tx.ExecContext(ctx, `UPDATE client_history SET status='received' WHERE id=?`, entry)
	}
	return handled, err
}

// Successful direct assistant responses may have no linked-device echo.
func (s *Service) finishPrivateReply(ctx context.Context, seq int64, channel, messageID, body string) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = s.recordPrivateMessage(ctx, tx, Message{Channel: channel, Sender: channel, ID: messageID, Original: body, FromMe: true, Time: time.Now()}, true); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE inbox SET reply=NULL,retry_at=NULL WHERE seq=?`, seq); err != nil {
		return err
	}
	return tx.Commit()
}
