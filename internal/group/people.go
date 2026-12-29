package group

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const personRoleColumn = `role TEXT NOT NULL DEFAULT 'user' CHECK (role IN ('user', 'admin'))`
const personRoleUpdatedColumn = `role_updated_at INTEGER NOT NULL DEFAULT 0`

const peopleSchema = `
CREATE TABLE IF NOT EXISTS people (
    jid TEXT PRIMARY KEY,
    phone_jid TEXT UNIQUE,
    name TEXT NOT NULL DEFAULT '',
    named_at INTEGER NOT NULL DEFAULT 0,
    ` + personRoleColumn + `,
    ` + personRoleUpdatedColumn + `,
    knowledge TEXT NOT NULL DEFAULT '',
    knowledge_updated_at INTEGER NOT NULL DEFAULT 0
);
INSERT OR IGNORE INTO people (jid)
    SELECT replace(replace(jid, '@hosted.lid', '@lid'), '@hosted', '@s.whatsapp.net')
    FROM (
        SELECT sender AS jid FROM inbox
        UNION ALL SELECT value FROM inbox, json_each(inbox.assignees)
        UNION ALL SELECT value FROM tasks, json_each(tasks.assignees)
        UNION ALL SELECT value FROM reminders, json_each(reminders.assignees)
        UNION ALL SELECT voter FROM food_poll_votes
    )
    WHERE NOT EXISTS (SELECT 1 FROM settings WHERE name='people_backfilled')
    AND (jid LIKE '%@lid' OR jid LIKE '%@s.whatsapp.net' OR jid LIKE '%@hosted' OR jid LIKE '%@hosted.lid');
INSERT OR IGNORE INTO settings (name, value) VALUES ('people_backfilled', 1);
`

func migratePersonRoles(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var hasRole bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pragma_table_info('people') WHERE name='role')`).Scan(&hasRole)
	if err != nil || hasRole {
		return err
	}
	_, err = tx.ExecContext(ctx, `ALTER TABLE people ADD COLUMN `+personRoleColumn+`;
		ALTER TABLE people ADD COLUMN `+personRoleUpdatedColumn)
	if err != nil {
		return err
	}
	return tx.Commit()
}

var (
	ErrUnknownPerson = errors.New("Person was not found.")
	ErrInvalidName   = errors.New("Enter a name of up to 64 characters on one line.")
	ErrInvalidRole   = errors.New("Choose Admin or Normal user.")
	setNamePattern   = regexp.MustCompile(`(?is)^(?:please[ \t]+)?(?:` +
		`call[ \t]+me[ \t]+as|` +
		`(?:update|change|set)[ \t]+my[ \t]+(?:(?:preferred[ \t]+)?name[ \t]+(?:to|as)|as)` +
		`)(?:[ \t]+(.*))?$`)
)

type Person struct {
	JID, PhoneJID, Name, Role string
}

func personJID(jid string) string {
	user, server, ok := strings.Cut(jid, "@")
	if !ok || user == "" {
		return ""
	}
	switch server {
	case "s.whatsapp.net", "hosted":
		return user + "@s.whatsapp.net"
	case "lid", "hosted.lid":
		return user + "@lid"
	}
	return ""
}

func (s *Service) observePerson(ctx context.Context, tx *sql.Tx, rawJID, rawAlt string) error {
	jid, alt := personJID(rawJID), personJID(rawAlt)
	if jid == "" {
		return nil
	}
	if alt == "" && s.LookupAlternateJID != nil {
		alt = personJID(s.LookupAlternateJID(ctx, jid))
	}
	phone, lid := jid, alt
	if strings.HasSuffix(jid, "@lid") {
		phone, lid = alt, jid
	}
	if !strings.HasSuffix(phone, "@s.whatsapp.net") || !strings.HasSuffix(lid, "@lid") {
		_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO people (jid)
			SELECT ? WHERE NOT EXISTS (SELECT 1 FROM people WHERE phone_jid=?)`, jid, jid)
		return err
	}

	// A phone-only record may predate WhatsApp's mapping. Keep the latest edit of each field.
	_, err := tx.ExecContext(ctx, `UPDATE people SET phone_jid=NULL WHERE phone_jid=? AND jid<>?`, phone, lid)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO people (jid, phone_jid, name, named_at, role, role_updated_at, knowledge, knowledge_updated_at)
		SELECT mapping.lid, mapping.phone, COALESCE(p.name, ''), COALESCE(p.named_at, 0),
			COALESCE(p.role, 'user'), COALESCE(p.role_updated_at, 0),
			COALESCE(p.knowledge, ''), COALESCE(p.knowledge_updated_at, 0)
		FROM (SELECT ? AS lid, ? AS phone) AS mapping LEFT JOIN people p ON p.jid=mapping.phone
		ON CONFLICT(jid) DO UPDATE SET phone_jid=excluded.phone_jid,
			name=CASE WHEN excluded.named_at>people.named_at THEN excluded.name ELSE people.name END,
			named_at=MAX(people.named_at, excluded.named_at),
			role=CASE WHEN excluded.role_updated_at>people.role_updated_at THEN excluded.role ELSE people.role END,
			role_updated_at=MAX(people.role_updated_at, excluded.role_updated_at),
			knowledge=CASE WHEN excluded.knowledge_updated_at>people.knowledge_updated_at THEN excluded.knowledge ELSE people.knowledge END,
			knowledge_updated_at=MAX(people.knowledge_updated_at, excluded.knowledge_updated_at)`, lid, phone)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM people WHERE jid=?`, phone)
	return err
}

func (s *Service) People(ctx context.Context) ([]Person, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT jid, COALESCE(phone_jid,''), name, role FROM people
		ORDER BY name='', name COLLATE NOCASE, jid`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var people []Person
	for rows.Next() {
		var person Person
		if err := rows.Scan(&person.JID, &person.PhoneJID, &person.Name, &person.Role); err != nil {
			return nil, err
		}
		people = append(people, person)
	}
	return people, rows.Err()
}

func cleanName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if !utf8.ValidString(name) || utf8.RuneCountInString(name) > 64 ||
		strings.ContainsAny(name, "@[]") || strings.ContainsFunc(name, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) || unicode.Is(unicode.Bidi_Control, r)
	}) {
		return "", ErrInvalidName
	}
	return name, nil
}

// UpdatePerson saves the supplied fields together. A nil field leaves its value unchanged.
func (s *Service) UpdatePerson(ctx context.Context, jid string, name, role *string) error {
	if name != nil {
		cleaned, err := cleanName(*name)
		if err != nil {
			return err
		}
		name = &cleaned
	}
	if role != nil && *role != "user" && *role != "admin" {
		return ErrInvalidRole
	}
	s.sends.Lock()
	defer s.sends.Unlock()
	jid = personJID(jid)
	now := time.Now()
	result, err := s.DB.ExecContext(ctx, `UPDATE people SET
		name=COALESCE(?1, name), named_at=CASE WHEN name<>?1 THEN MAX(named_at, ?2) ELSE named_at END,
		role=COALESCE(?3, role), role_updated_at=CASE WHEN role<>?3 THEN ?4 ELSE role_updated_at END
		WHERE jid=?5 OR phone_jid=?5`, name, now.Unix(), role, now.UnixNano(), jid)
	if err != nil {
		return err
	}
	if count, err := result.RowsAffected(); err != nil || count == 0 {
		if err != nil {
			return err
		}
		return ErrUnknownPerson
	}
	return nil
}

func requestedName(body string) (string, bool) {
	match := setNamePattern.FindStringSubmatch(strings.TrimSpace(body))
	if match == nil {
		return "", false
	}
	return strings.TrimSpace(strings.TrimSuffix(match[1], "?")), true
}

func asksName(body string) bool {
	switch strings.ToLower(strings.Join(strings.Fields(strings.Trim(body, " .!?")), " ")) {
	case "what is my name", "what's my name", "what’s my name":
		return true
	default:
		return false
	}
}

// IsNameRequest lets a person set or check their name in a direct WhatsApp chat.
func IsNameRequest(body string) bool {
	_, set := requestedName(body)
	return set || asksName(body)
}

type personQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func isAdmin(ctx context.Context, db personQuery, sender string) (bool, error) {
	jid := personJID(sender)
	var admin bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM people WHERE (jid=? OR phone_jid=?) AND role='admin')`, jid, jid).Scan(&admin)
	return admin, err
}

func personName(ctx context.Context, db personQuery, jid string) (string, error) {
	var name string
	jid = personJID(jid)
	err := db.QueryRowContext(ctx, `SELECT name FROM people WHERE jid=? OR phone_jid=?`, jid, jid).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return name, err
}

func (s *Service) replyToNameRequest(ctx context.Context, tx *sql.Tx, sender, name string, set bool, received int64) (string, error) {
	if set {
		name, err := cleanName(name)
		if err != nil || name == "" {
			return "Send “call me as” followed by a short name.", nil
		}
		jid := personJID(sender)
		result, err := tx.ExecContext(ctx, `UPDATE people SET name=?, named_at=?
			WHERE (jid=? OR phone_jid=?) AND named_at<=?`, name, received, jid, jid, received)
		if err != nil {
			return "", err
		}
		if count, err := result.RowsAffected(); err != nil || count > 0 {
			return "Got it, I’ll call you " + name + ".", err
		}
	}
	name, err := personName(ctx, tx, sender)
	if name != "" {
		return "I call you " + name + ".", err
	}
	return "I don’t have a name saved for you yet. Try “call me as Fathah”.", err
}

func savedAudience(ctx context.Context, db personQuery, assignees []string) (string, error) {
	var names []string
	unnamed := 0
	for _, jid := range assignees {
		name, err := personName(ctx, db, jid)
		if err != nil {
			return "", err
		}
		if name == "" {
			unnamed++
		} else {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return "", nil
	}
	switch {
	case unnamed == 1:
		names = append(names, "one other tagged person")
	case unnamed > 1:
		names = append(names, fmt.Sprintf("%d other tagged people", unnamed))
	}
	if len(names) == 1 {
		return names[0], nil
	}
	last := len(names) - 1
	return strings.Join(names[:last], ", ") + " and " + names[last], nil
}
