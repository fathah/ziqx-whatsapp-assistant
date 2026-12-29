package group

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const clientSchema = `
CREATE TABLE IF NOT EXISTS clients (
    id INTEGER PRIMARY KEY,
    name TEXT NOT NULL,
    company TEXT NOT NULL DEFAULT '',
    whatsapp TEXT UNIQUE,
    website TEXT NOT NULL DEFAULT '',
    project TEXT NOT NULL DEFAULT ''
);
`

type Client struct {
	ID                                        int64
	Name, Company, WhatsApp, Website, Project string
	ManualCount                               int
}

var (
	ErrClientName     = errors.New("Provide the client's name.")
	ErrClientDetails  = errors.New("Use up to 120 characters for names, 240 for the project and 500 for the website.")
	ErrClientPhone    = errors.New("Check the WhatsApp number. Include the country code for numbers outside India.")
	ErrClientWebsite  = errors.New("Enter a website such as example.com or https://example.com.")
	ErrClientExists   = errors.New("A client with that WhatsApp number already exists.")
	ErrUnknownClient  = errors.New("Client was not found.")
	clientPhoneFormat = regexp.MustCompile(`^\+?[0-9][0-9 ().-]*[0-9]$`)
)

func IsClientInputError(err error) bool {
	return errors.Is(err, ErrClientName) || errors.Is(err, ErrClientDetails) || errors.Is(err, ErrClientPhone) ||
		errors.Is(err, ErrClientWebsite) || errors.Is(err, ErrClientExists) || errors.Is(err, ErrUnknownClient) || errors.Is(err, ErrUnknownClientReply)
}

func clientPhone(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	if !clientPhoneFormat.MatchString(raw) {
		return "", ErrClientPhone
	}
	number := strings.NewReplacer(" ", "", "(", "", ")", "", ".", "", "-", "").Replace(raw)
	switch {
	case strings.HasPrefix(number, "+"):
		number = number[1:]
	case strings.HasPrefix(number, "00"):
		number = number[2:]
	case len(number) == 12 && strings.HasPrefix(number, "91"):
		// A country code was already supplied.
	default:
		number = "91" + strings.TrimPrefix(number, "0")
	}
	if len(number) < 7 || len(number) > 15 || number[0] == '0' ||
		strings.HasPrefix(number, "91") && len(number) != 12 && len(number) != 11 {
		return "", ErrClientPhone
	}
	return "+" + number, nil
}

func (c Client) CheckNumber() bool {
	return strings.HasPrefix(c.WhatsApp, "+91") && len(c.WhatsApp) != 13
}

func (c *Client) normalize() error {
	for field, limit := range map[*string]int{&c.Name: 120, &c.Company: 120, &c.Project: 240, &c.Website: 500, &c.WhatsApp: 50} {
		*field = strings.Join(strings.Fields(*field), " ")
		if !utf8.ValidString(*field) || utf8.RuneCountInString(*field) > limit || strings.ContainsFunc(*field, func(r rune) bool {
			return unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)
		}) {
			return ErrClientDetails
		}
	}
	if c.Name == "" {
		return ErrClientName
	}
	phone, err := clientPhone(c.WhatsApp)
	if err != nil {
		return err
	}
	c.WhatsApp = phone
	if c.Website != "" {
		address := c.Website
		if !strings.Contains(address, "://") {
			address = "https://" + address
		}
		u, err := url.Parse(address)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || !strings.Contains(u.Hostname(), ".") || u.User != nil || strings.Contains(address, " ") {
			return ErrClientWebsite
		}
	}
	return nil
}

func (s *Service) Clients(ctx context.Context) ([]Client, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id, name, company, COALESCE(whatsapp,''), website, project,
		(SELECT COUNT(*) FROM client_history WHERE client_id=clients.id AND status='manual')
		FROM clients ORDER BY id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var clients []Client
	for rows.Next() {
		var c Client
		if err := rows.Scan(&c.ID, &c.Name, &c.Company, &c.WhatsApp, &c.Website, &c.Project, &c.ManualCount); err != nil {
			return nil, err
		}
		clients = append(clients, c)
	}
	return clients, rows.Err()
}

func (s *Service) SaveClient(ctx context.Context, c Client) error {
	if err := c.normalize(); err != nil {
		return err
	}
	s.sends.Lock()
	defer s.sends.Unlock()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := saveClient(ctx, tx, c); err != nil {
		return err
	}
	return tx.Commit()
}

func saveClient(ctx context.Context, tx *sql.Tx, c Client) error {
	if c.WhatsApp != "" {
		var duplicate bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM clients WHERE whatsapp=? AND id<>?)`, c.WhatsApp, c.ID).Scan(&duplicate)
		if err != nil {
			return err
		}
		if duplicate {
			return ErrClientExists
		}
	}
	if c.ID == 0 {
		_, err := tx.ExecContext(ctx, `INSERT INTO clients (name,company,whatsapp,website,project) VALUES (?,?,NULLIF(?,''),?,?)`,
			c.Name, c.Company, c.WhatsApp, c.Website, c.Project)
		return err
	}
	result, err := tx.ExecContext(ctx, `UPDATE clients SET name=?,company=?,whatsapp=NULLIF(?,''),website=?,project=? WHERE id=?`,
		c.Name, c.Company, c.WhatsApp, c.Website, c.Project, c.ID)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err == nil && count == 0 {
		return ErrUnknownClient
	}
	return err
}

type clientExtractor interface {
	ExtractClient(context.Context, string) (Client, error)
}

const adminOnly = "Only a Ziqxy admin can add clients."

func (s *Service) prepareClient(ctx context.Context, sender, body string) (Client, string, error) {
	admin, err := isAdmin(ctx, s.DB, sender)
	if err != nil || !admin {
		return Client{}, adminOnly, err
	}
	extractor, ok := s.AI.(clientExtractor)
	if !ok {
		return Client{}, "I need Jev connected to add clients.", nil
	}
	c, err := extractor.ExtractClient(ctx, body)
	if err != nil {
		s.Log.Warn("client extraction failed", "error", err)
		return Client{}, "I couldn't read the client details. Please try again with the client's name and contact details.", nil
	}
	// WhatsApp can only create records, never edit an existing client.
	c.ID = 0
	if err := c.normalize(); err != nil {
		return Client{}, err.Error(), nil
	}
	return c, "", nil
}

func addClientFromGroup(ctx context.Context, tx *sql.Tx, sender string, c Client) (string, error) {
	// The panel may have revoked the sender's role while Jev was running.
	admin, err := isAdmin(ctx, tx, sender)
	if err != nil || !admin {
		return adminOnly, err
	}
	if err := saveClient(ctx, tx, c); err != nil {
		if errors.Is(err, ErrClientExists) {
			return "I didn't add another client. Check the WhatsApp number in the Clients panel.", nil
		}
		return "", err
	}
	reply := "Added " + c.Name + " as a client."
	if c.CheckNumber() {
		reply += " Please check the WhatsApp number. It has only 9 digits after +91."
	}
	return reply, nil
}
