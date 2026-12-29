package group

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

const clientReplySchema = `
CREATE UNIQUE INDEX IF NOT EXISTS client_sent_message ON client_drafts(send_id) WHERE send_id IS NOT NULL;
CREATE TABLE IF NOT EXISTS client_replies (
    draft_seq INTEGER NOT NULL REFERENCES client_drafts(inbox_seq),
    inbound_id TEXT NOT NULL,
    text TEXT,
    attachment BLOB,
    reply_id TEXT NOT NULL,
    attachment_id TEXT,
    retry_at INTEGER,
    attempts INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (draft_seq, inbound_id)
);
CREATE INDEX IF NOT EXISTS client_replies_pending ON client_replies(retry_at) WHERE retry_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS client_replies_inbound ON client_replies(inbound_id);
CREATE UNIQUE INDEX IF NOT EXISTS client_reply_notice ON client_replies(reply_id);
CREATE UNIQUE INDEX IF NOT EXISTS client_reply_media ON client_replies(attachment_id) WHERE attachment_id IS NOT NULL;
CREATE TABLE IF NOT EXISTS inbox_client_forwards (
    inbox_seq INTEGER PRIMARY KEY REFERENCES inbox(seq),
    draft_seq INTEGER NOT NULL REFERENCES client_drafts(inbox_seq),
    quoted_text TEXT NOT NULL
);
`

func (s *Service) privateSenderPhone(ctx context.Context, tx *sql.Tx, m Message) (string, error) {
	jid := personJID(m.Sender)
	if m.FromMe {
		jid = personJID(m.Channel)
	}
	if jid == "" || personJID(m.Channel) != jid {
		return "", nil
	}
	if strings.HasSuffix(jid, "@lid") {
		alt := personJID(m.SenderAlt)
		if alt == "" && s.LookupAlternateJID != nil {
			alt = personJID(s.LookupAlternateJID(ctx, jid))
		}
		if alt == "" {
			err := tx.QueryRowContext(ctx, `SELECT phone_jid FROM people WHERE jid=? AND phone_jid IS NOT NULL`, jid).Scan(&alt)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return "", err
			}
		}
		jid = alt
	}
	if !strings.HasSuffix(jid, "@s.whatsapp.net") {
		return "", nil
	}
	return "+" + strings.TrimSuffix(jid, "@s.whatsapp.net"), nil
}

// Only infer a destination when every recent send points to the same group,
// admin and client. Count revoked routes too so a revocation cannot silently
// redirect a private message to another group.
func recentClientMessage(ctx context.Context, tx *sql.Tx, phone string, at time.Time) (string, error) {
	var id string
	err := tx.QueryRowContext(ctx, `WITH recent AS (
		SELECT l.rowid AS delivery,l.sent_at,i.channel,COALESCE(p.jid,i.sender) AS requester,d.send_id,
			json_extract(d.choices,'$[0].ID') AS client_id
		FROM client_deliveries l JOIN client_drafts d ON d.inbox_seq=l.draft_seq
		JOIN inbox i ON i.seq=l.draft_seq LEFT JOIN people p ON i.sender=p.jid OR i.sender=p.phone_jid
		WHERE l.phone=? AND l.sent_at>? AND l.sent_at<=?
	)
	SELECT send_id FROM recent
	WHERE (SELECT COUNT(*) FROM (SELECT DISTINCT channel,requester,client_id FROM recent))=1
	ORDER BY sent_at DESC,delivery DESC LIMIT 1`, phone, at.Add(-24*time.Hour).Unix(), at.Unix()).Scan(&id)
	return id, err
}

func (s *Service) queueClientReply(ctx context.Context, tx *sql.Tx, m Message, senderPhone string, entry int64, text string) (bool, error) {
	var err error
	if m.ReplyTo == "" {
		m.ReplyTo, err = recentClientMessage(ctx, tx, senderPhone, m.Time)
		if errors.Is(err, sql.ErrNoRows) {
			// Leave ambiguous replies in WhatsApp for the team to handle.
			return true, nil
		}
		if err != nil {
			return true, err
		}
	}

	var source int64
	var phone, name, requester, status string
	var approved bool
	err = tx.QueryRowContext(ctx, `SELECT d.inbox_seq,json_extract(d.choices,'$[0].Phone'),json_extract(d.choices,'$[0].Name'),
		i.sender,d.status,c.approved AND c.present AND NOT c.personal
		AND EXISTS(SELECT 1 FROM clients WHERE id=json_extract(d.choices,'$[0].ID') AND whatsapp=?1)
		FROM client_drafts d JOIN inbox i ON i.seq=d.inbox_seq JOIN channels c ON c.jid=i.channel
		WHERE d.send_id=?2`, senderPhone, m.ReplyTo).Scan(&source, &phone, &name, &requester, &status, &approved)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil || !approved || status != "sent" || senderPhone != phone {
		return true, err
	}
	if admin, err := isAdmin(ctx, tx, requester); err != nil || !admin {
		return true, err
	}

	notice := "*" + name + " replied*"
	if text != "" {
		notice += "\n\n" + text
	}
	id := s.Sender.NewMessageID()
	var attachmentID any
	if len(m.ClientAttachment) != 0 {
		attachmentID = s.Sender.NewMessageID()
	}
	// Replayed messages from before history was enabled can already have a
	// delivery record. Only mark the new entry pending if we queued a relay.
	result, err := tx.ExecContext(ctx, `INSERT INTO client_replies (draft_seq,inbound_id,text,attachment,reply_id,attachment_id,retry_at)
		SELECT ?,?,?,?,?,?,? WHERE NOT EXISTS (
			SELECT 1 FROM client_replies r JOIN client_drafts d ON d.inbox_seq=r.draft_seq
			WHERE r.inbound_id=? AND json_extract(d.choices,'$[0].Phone')=?)`,
		source, m.ID, notice, m.ClientAttachment, id, attachmentID, time.Now().Unix(), m.ID, phone)
	if err != nil {
		return true, err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return true, err
	}
	_, err = tx.ExecContext(ctx, `UPDATE client_history SET status='pending',draft_seq=? WHERE id=?`, source, entry)
	return true, err
}

// Deliver the tagged notification first. A retry of an attachment must not
// repeat the notification. Keep the inbound ID after delivery for deduplication.
func (s *Service) sendClientReply(ctx context.Context) (bool, error) {
	s.sends.Lock()
	defer s.sends.Unlock()
	var source int64
	var original Message
	var groupID, inboundID, id, text, attachmentID string
	var attachment []byte
	var attempts int
	err := s.DB.QueryRowContext(ctx, `SELECT r.draft_seq,r.inbound_id,r.reply_id,COALESCE(r.text,''),r.attachment,
		COALESCE(r.attachment_id,''),r.attempts,i.channel,i.sender,i.message_id,i.memory
		FROM client_replies r JOIN inbox i ON i.seq=r.draft_seq JOIN channels c ON c.jid=i.channel
		WHERE r.retry_at<=? AND c.approved=1 AND c.present=1 AND c.personal=0
		AND (SELECT value FROM settings WHERE name='paused')=0 ORDER BY r.retry_at,r.rowid LIMIT 1`, time.Now().Unix()).
		Scan(&source, &inboundID, &id, &text, &attachment, &attachmentID, &attempts, &groupID, &original.Sender, &original.ID, &original.Original)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	admin, err := isAdmin(ctx, s.DB, original.Sender)
	if err != nil {
		return false, err
	}
	if admin {
		sendCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
		if text != "" {
			err = s.Sender.SendReply(sendCtx, groupID, id, text, original, original.Sender)
		} else {
			err = s.Sender.SendAttachment(sendCtx, groupID, attachmentID, attachment)
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if err != nil {
			s.Log.Warn("client reply delivery will be retried", "error", err)
			_, err = s.DB.ExecContext(ctx, `UPDATE client_replies SET attempts=attempts+1,retry_at=? WHERE draft_seq=? AND inbound_id=?`, nextAttempt(attempts), source, inboundID)
			return true, err
		}
	}
	if admin && text != "" && len(attachment) > 0 {
		_, err = s.DB.ExecContext(ctx, `UPDATE client_replies SET text=NULL,attempts=0 WHERE draft_seq=? AND inbound_id=?`, source, inboundID)
		return true, err
	}
	status := "forwarded"
	if !admin {
		status = "manual"
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `UPDATE client_replies SET text=NULL,attachment=NULL,retry_at=NULL WHERE draft_seq=? AND inbound_id=?`, source, inboundID); err != nil {
		return false, err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE client_history SET status=? WHERE draft_seq=? AND message_id=? AND status='pending'`, status, source, inboundID); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
