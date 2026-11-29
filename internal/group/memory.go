package group

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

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
