package group

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

const MemoryPageSize = 25
const MaxMemoryBytes = 65536

var (
	ErrInvalidMemory = errors.New("Enter valid memory text of up to 65,536 bytes.")
	ErrUnknownMemory = errors.New("Memory entry was not found.")
)

type MemoryChat struct {
	JID, Name string
	Personal  bool
}

type MemoryEntry struct {
	ID, ReceivedAt     int64
	Chat, Sender, Text string
}

type MemoryFilter struct {
	Chat, Person, Search string
	Before               int64
}

func (s *Service) MemoryChats(ctx context.Context) ([]MemoryChat, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT c.jid,
		COALESCE(NULLIF(c.name,''), NULLIF(p.name,''), c.jid), c.personal
		FROM channels c LEFT JOIN people p ON c.personal=1 AND (p.jid=c.jid OR p.phone_jid=c.jid)
		WHERE EXISTS (SELECT 1 FROM inbox i WHERE i.channel=c.jid AND i.memory<>'')
		ORDER BY c.personal, 2 COLLATE NOCASE, c.jid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var chats []MemoryChat
	for rows.Next() {
		var chat MemoryChat
		if err := rows.Scan(&chat.JID, &chat.Name, &chat.Personal); err != nil {
			return nil, err
		}
		chats = append(chats, chat)
	}
	return chats, rows.Err()
}

func (s *Service) MemoryEntries(ctx context.Context, filter MemoryFilter) ([]MemoryEntry, error) {
	var jid string
	if filter.Person != "" {
		err := s.DB.QueryRowContext(ctx, `SELECT jid FROM people
			WHERE jid=? OR phone_jid=?`, filter.Person, filter.Person).Scan(&jid)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT i.seq, i.received_at,
		COALESCE(NULLIF(c.name,''), CASE WHEN c.personal=1 THEN 'Private chat' END, c.jid),
		COALESCE(NULLIF(p.name,''), i.sender), i.memory
		FROM inbox i JOIN channels c ON i.channel=c.jid
		LEFT JOIN people p ON p.jid=replace(replace(i.sender,'@hosted.lid','@lid'),'@hosted','@s.whatsapp.net')
			OR p.phone_jid=replace(i.sender,'@hosted','@s.whatsapp.net')
		WHERE i.memory<>'' AND (?='' OR i.channel=?) AND (?='' OR p.jid=?)
			AND (?='' OR instr(lower(i.memory),lower(?))>0) AND (?=0 OR i.seq<?)
		ORDER BY i.seq DESC LIMIT ?`, filter.Chat, filter.Chat, jid, jid, filter.Search, filter.Search,
		filter.Before, filter.Before, MemoryPageSize+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []MemoryEntry
	for rows.Next() {
		var entry MemoryEntry
		if err := rows.Scan(&entry.ID, &entry.ReceivedAt, &entry.Chat, &entry.Sender, &entry.Text); err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

func (s *Service) MemoryText(ctx context.Context, id int64) (string, error) {
	var value string
	err := s.DB.QueryRowContext(ctx, `SELECT memory FROM inbox WHERE seq=? AND memory<>''`, id).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrUnknownMemory
	}
	return value, err
}

func (s *Service) SetMemoryEntry(ctx context.Context, id int64, value string) error {
	value = strings.TrimSpace(value)
	if value == "" || len(value) > MaxMemoryBytes || !utf8.ValidString(value) || strings.ContainsRune(value, 0) {
		return ErrInvalidMemory
	}
	result, err := s.DB.ExecContext(ctx, `UPDATE inbox SET memory=?, context_text=? WHERE seq=? AND memory<>''`,
		value, value, id)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count == 0 {
		return ErrUnknownMemory
	}
	return err
}

func (s *Service) memory(ctx context.Context, tx *sql.Tx, channel, query string, current int64) (string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT received_at, memory FROM inbox
		WHERE channel=? AND seq<? AND memory<>'' AND (?='' OR instr(lower(memory), lower(?))>0)
		ORDER BY seq DESC LIMIT 5`, channel, current, query, query)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var at int64
		var body string
		if err := rows.Scan(&at, &body); err != nil {
			return "", err
		}
		body = strings.Join(strings.Fields(body), " ")
		characters := []rune(body)
		if len(characters) > 300 {
			body = string(characters[:300]) + "…"
		}
		lines = append(lines, fmt.Sprintf("%s · %s", time.Unix(at, 0).In(s.Location).Format("2006-01-02 15:04"), body))
	}
	if len(lines) == 0 {
		return "No matching messages in this group's memory.", rows.Err()
	}
	return "Group memory\n" + strings.Join(lines, "\n"), rows.Err()
}

func (s *Service) recentContext(ctx context.Context, channel string, before int64) ([]string, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT substr(context_text, 1, 500), COALESCE(substr(answer_text,1,500),'') FROM inbox
		WHERE channel=? AND seq<? AND context_text<>'' ORDER BY seq DESC LIMIT 8`, channel, before)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var history []string
	for rows.Next() {
		var text, answer string
		if err := rows.Scan(&text, &answer); err != nil {
			return nil, err
		}
		if answer != "" {
			text += "\nAssistant replied: " + answer
		}
		history = append(history, text)
	}
	return history, rows.Err()
}
