package group

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

const knowledgeSchema = `
CREATE TABLE IF NOT EXISTS group_knowledge (
    channel TEXT PRIMARY KEY REFERENCES channels(jid),
    notes TEXT NOT NULL
);
`

const MaxKnowledgeBytes = 16000

var ErrInvalidKnowledge = errors.New("Knowledge base notes must be valid text of up to 16,000 bytes.")

type Knowledge struct {
	Group, Contact, ChatScope string
}

type knowledgeKey struct{}

func KnowledgeFromContext(ctx context.Context) Knowledge {
	knowledge, _ := ctx.Value(knowledgeKey{}).(Knowledge)
	return knowledge
}

func (s *Service) withKnowledge(ctx context.Context, channel, sender string, personal bool) (context.Context, error) {
	var knowledge Knowledge
	jid := personJID(sender)
	err := s.DB.QueryRowContext(ctx, `SELECT
		COALESCE((SELECT notes FROM group_knowledge WHERE channel=?), ''),
		COALESCE((SELECT knowledge FROM people WHERE jid=? OR phone_jid=?), '')`,
		channel, jid, jid).Scan(&knowledge.Group, &knowledge.Contact)
	if err != nil || knowledge == (Knowledge{}) {
		return ctx, err
	}
	knowledge.ChatScope = "group"
	if personal {
		knowledge.ChatScope = "private"
	}
	return context.WithValue(ctx, knowledgeKey{}, knowledge), nil
}

func (s *Service) KnowledgeNotes(ctx context.Context, scope, target string) (string, error) {
	var notes string
	var err error
	switch scope {
	case "group":
		err = s.DB.QueryRowContext(ctx, `SELECT COALESCE(k.notes,'') FROM channels c
			LEFT JOIN group_knowledge k ON k.channel=c.jid WHERE c.jid=? AND c.personal=0`, target).Scan(&notes)
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrUnknownGroup
		}
	case "contact":
		jid := personJID(target)
		err = s.DB.QueryRowContext(ctx, `SELECT knowledge FROM people WHERE jid=? OR phone_jid=?`, jid, jid).Scan(&notes)
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrUnknownPerson
		}
	default:
		return "", ErrInvalidKnowledge
	}
	return notes, err
}

func (s *Service) SetKnowledgeNotes(ctx context.Context, scope, target, notes string) error {
	notes = strings.TrimSpace(notes)
	if len(notes) > MaxKnowledgeBytes || !utf8.ValidString(notes) || strings.ContainsRune(notes, 0) {
		return ErrInvalidKnowledge
	}
	var result sql.Result
	var err, missing error
	switch scope {
	case "group":
		result, err = s.DB.ExecContext(ctx, `INSERT INTO group_knowledge (channel, notes)
			SELECT jid, ? FROM channels WHERE jid=? AND personal=0
			ON CONFLICT(channel) DO UPDATE SET notes=excluded.notes`, notes, target)
		missing = ErrUnknownGroup
	case "contact":
		jid := personJID(target)
		result, err = s.DB.ExecContext(ctx, `UPDATE people SET knowledge=?, knowledge_updated_at=?
			WHERE jid=? OR phone_jid=?`, notes, time.Now().UnixNano(), jid, jid)
		missing = ErrUnknownPerson
	default:
		return ErrInvalidKnowledge
	}
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count == 0 {
		return missing
	}
	return err
}
