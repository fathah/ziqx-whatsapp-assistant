package group

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const clientMessageSchema = `
CREATE TABLE IF NOT EXISTS client_drafts (
    inbox_seq INTEGER PRIMARY KEY REFERENCES inbox(seq),
    message TEXT NOT NULL,
    choices TEXT NOT NULL,
    due_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending',
    confirmation_seq INTEGER UNIQUE REFERENCES inbox(seq),
    send_id TEXT,
    retry_at INTEGER,
    attempts INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS client_messages_due ON client_drafts(retry_at) WHERE status='queued';
CREATE TABLE IF NOT EXISTS client_deliveries (
    draft_seq INTEGER NOT NULL UNIQUE REFERENCES client_drafts(inbox_seq),
    phone TEXT NOT NULL,
    sent_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS client_delivery_time ON client_deliveries(phone, sent_at);
`

type ClientMessage struct {
	Recipient string `json:"recipient"`
	Message   string `json:"message"`
	RemindAt  string `json:"remind_at"`
}

type clientMessageWriter interface {
	DraftClientMessage(context.Context, string, time.Time, bool) (ClientMessage, error)
}

// The reply writer gets just the current exchange. It cannot choose an
// address, schedule a delivery or approve its own draft.
type ClientReplyRequest struct {
	ClientName      string `json:"client_name"`
	PreviousMessage string `json:"previous_message"`
	ClientReply     string `json:"client_reply"`
	Instruction     string `json:"instruction"`
}

type clientReplyWriter interface {
	DraftClientReply(context.Context, ClientReplyRequest) (string, error)
}

var namedClientRequest = regexp.MustCompile(`(?i)^(?:(?:hi|hey|hello),? )?(?:(?:can|could|would) you )?(?:please )?(ask|remind) ([\pL\pM][\pL\pM .’'-]{0,118}?) (?:about|for|regarding|to|of|that|if) .+`)
var relativeClientTime = regexp.MustCompile(`(?i)\b(?:today|tomorrow)\s+(?:at\s+)?(?:[0-9]{1,2}(?::[0-5][0-9])?\s*(?:am|pm)|[0-9]{1,2}:[0-5][0-9])$`)

// Keep a named client request out of the group task/reminder path.
func namedClientAction(body string) Action {
	parts := namedClientRequest.FindStringSubmatch(strings.Join(strings.Fields(body), " "))
	if parts == nil {
		return Action{}
	}
	switch strings.ToLower(strings.Fields(parts[2])[0]) {
	case "me", "us", "everyone", "everybody", "all", "team", "group", "the", "my", "our", "myself", "him", "her", "them":
		return Action{}
	}
	kind := ContactClient
	if strings.EqualFold(parts[1], "remind") {
		kind = RemindClient
	}
	return Action{Kind: kind, ClientName: parts[2]}
}

// A confirmation refers to this exact ordered snapshot, even if the directory changes.
type clientTarget struct {
	ID                   int64
	Name, Company, Phone string
}

type clientDraft struct {
	Message string
	Choices []clientTarget
	DueAt   int64
}

const (
	clientAdminOnly    = "Only a Ziqxy admin can message clients."
	clientNumberNeeded = "Please check this client's WhatsApp number in the Clients panel, then ask me again."
	clientChanged      = "The client's details changed. Please request a fresh draft."
	clientTimeNeeded   = "Please include a future delivery time, like “remind Abdullah about payment tomorrow at 9am”."
	clientWriterNeeded = "I need my text provider connected to draft client messages."
	clientDraftFailed  = "I couldn't draft that message. Please try again."
	clientReplyNeeded  = "Reply to the forwarded message with what you'd like me to say to the client."
)

func nameWords(text string) string {
	return strings.ToLower(strings.Join(strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsMark(r)
	}), " "))
}

func (c clientTarget) label() string {
	label := c.Name
	if c.Company != "" {
		label += " · " + c.Company
	}
	if len(c.Phone) >= 4 {
		label += " · …" + c.Phone[len(c.Phone)-4:]
	}
	return label
}

func (c clientTarget) usable() bool {
	phone, err := clientPhone(c.Phone)
	return err == nil && phone != "" && phone == c.Phone && !(Client{WhatsApp: phone}).CheckNumber()
}

func validClientMessage(text string) bool {
	return text != "" && len(text) <= 1200 && !strings.Contains(text, "[member ") &&
		!strings.ContainsFunc(text, func(r rune) bool { return unicode.Is(unicode.Bidi_Control, r) || unicode.IsControl(r) && r != '\n' })
}

func (s *Service) prepareClientDraft(ctx context.Context, sender, body string, received time.Time, action Action) (clientDraft, string, error) {
	scheduled := action.Kind == RemindClient
	admin, err := isAdmin(ctx, s.DB, sender)
	if err != nil || !admin {
		return clientDraft{}, clientAdminOnly, err
	}
	writer, ok := s.AI.(clientMessageWriter)
	if !ok {
		return clientDraft{}, clientWriterNeeded, nil
	}
	result, err := writer.DraftClientMessage(ctx, body, received.In(s.Location), scheduled)
	if errors.Is(err, ErrTextProviderMissing) {
		return clientDraft{}, clientWriterNeeded, nil
	}
	if err != nil {
		s.Log.Warn("client draft unavailable", "error", err)
		return clientDraft{}, clientDraftFailed, nil
	}
	if action.ClientName != "" {
		result.Recipient = action.ClientName
	}
	name := nameWords(result.Recipient)
	if name == "" || !strings.Contains(" "+nameWords(body)+" ", " "+name+" ") {
		return clientDraft{}, "Who should I message? Include the client's name and what to say.", nil
	}
	draft := clientDraft{Message: strings.TrimSpace(result.Message)}
	if !validClientMessage(draft.Message) {
		return clientDraft{}, "What would you like me to say to the client?", nil
	}
	if scheduled || result.RemindAt != "" {
		when, err := parseTime(result.RemindAt, s.Location)
		if explicit := relativeClientTime.FindString(strings.TrimRight(body, " .!?")); scheduled && explicit != "" {
			local := received.In(s.Location)
			when, err = meetingTime(explicit, local, local)
		}
		if err != nil || !when.After(time.Now()) {
			return clientDraft{}, clientTimeNeeded, nil
		}
		draft.DueAt = when.Unix()
	}
	clients, err := s.Clients(ctx)
	if err != nil {
		return clientDraft{}, "", err
	}
	// Include all matching names, even when one is also an exact match.
	for _, c := range clients {
		if strings.Contains(" "+nameWords(c.Name), " "+name) {
			draft.Choices = append(draft.Choices, clientTarget{c.ID, c.Name, c.Company, c.WhatsApp})
		}
	}
	switch {
	case len(draft.Choices) == 0:
		return clientDraft{}, "I couldn't find that name in Clients. Check the spelling or add the client first.", nil
	case len(draft.Choices) > 10:
		return clientDraft{}, "Several clients match. Please include more of their name.", nil
	case len(draft.Choices) == 1 && !draft.Choices[0].usable():
		return clientDraft{}, clientNumberNeeded, nil
	}
	return draft, "", nil
}

func requesterIsAdmin(ctx context.Context, db personQuery, requester, sender string) (bool, error) {
	var admin bool
	err := db.QueryRowContext(ctx, `SELECT role='admin' FROM people
		WHERE (jid=?1 OR phone_jid=?1) AND (jid=?2 OR phone_jid=?2)`, personJID(requester), personJID(sender)).Scan(&admin)
	return admin, err
}

func (s *Service) prepareClientFollowup(ctx context.Context, source int64, sender, body, quoted string) (clientDraft, string, error) {
	var requester, choices, previous string
	err := s.DB.QueryRowContext(ctx, `SELECT i.sender,d.choices,d.message FROM client_drafts d
		JOIN inbox i ON i.seq=d.inbox_seq WHERE d.inbox_seq=? AND d.status='sent'`, source).Scan(&requester, &choices, &previous)
	if errors.Is(err, sql.ErrNoRows) {
		return clientDraft{}, "This conversation is closed. Please request a new draft.", nil
	}
	if err != nil {
		return clientDraft{}, "", err
	}
	admin, err := requesterIsAdmin(ctx, s.DB, requester, sender)
	if errors.Is(err, sql.ErrNoRows) {
		return clientDraft{}, "Only the tagged admin can reply to this client message.", nil
	}
	if err != nil || !admin {
		return clientDraft{}, clientAdminOnly, err
	}
	var draft clientDraft
	if err := json.Unmarshal([]byte(choices), &draft.Choices); err != nil {
		return clientDraft{}, "", err
	}
	if len(draft.Choices) != 1 || !draft.Choices[0].usable() {
		return clientDraft{}, clientNumberNeeded, nil
	}
	target := draft.Choices[0]
	if current, err := target.current(ctx, s.DB); err != nil || !current {
		return clientDraft{}, clientChanged, err
	}
	if strings.TrimSpace(body) == "" || len(body) > maxRequestBytes {
		return clientDraft{}, clientReplyNeeded, nil
	}
	writer, ok := s.AI.(clientReplyWriter)
	if !ok {
		return clientDraft{}, clientWriterNeeded, nil
	}
	// WhatsApp includes the notification header and admin mention in a text
	// quote. Attachment quotes may have no text at all.
	_, clientText, _ := strings.Cut(quoted, "*"+target.Name+" replied*\n\n")
	draft.Message, err = writer.DraftClientReply(ctx, ClientReplyRequest{
		ClientName: target.Name, PreviousMessage: previous, ClientReply: clientText, Instruction: body,
	})
	if errors.Is(err, ErrTextProviderMissing) {
		return clientDraft{}, clientWriterNeeded, nil
	}
	if err != nil {
		s.Log.Warn("client reply draft unavailable", "error", err)
		return clientDraft{}, clientDraftFailed, nil
	}
	draft.Message = strings.TrimSpace(draft.Message)
	if !validClientMessage(draft.Message) {
		return clientDraft{}, clientReplyNeeded, nil
	}
	return draft, "", nil
}

func (s *Service) clientTime(due int64) string {
	return time.Unix(due, 0).In(s.Location).Format("Mon, 2 Jan 2006 at 3:04 PM MST")
}

func (s *Service) saveClientDraft(ctx context.Context, tx *sql.Tx, seq int64, sender string, draft clientDraft) (string, error) {
	admin, err := isAdmin(ctx, tx, sender)
	if err != nil || !admin {
		return clientAdminOnly, err
	}
	choices, err := json.Marshal(draft.Choices)
	if err != nil {
		return "", err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO client_drafts (inbox_seq,message,choices,due_at,expires_at) VALUES (?,?,?,?,?)`,
		seq, draft.Message, string(choices), draft.DueAt, time.Now().Add(30*time.Minute).Unix())
	if err != nil {
		return "", err
	}

	var preview strings.Builder
	verb := "send"
	if draft.DueAt != 0 {
		fmt.Fprintf(&preview, "*Send on %s*\n", s.clientTime(draft.DueAt))
		verb = "schedule"
	}
	if len(draft.Choices) == 1 {
		fmt.Fprintf(&preview, "*Draft for %s*\n\n%s\n\nReply “%s” within 30 minutes to confirm or “cancel” to discard.", draft.Choices[0].label(), draft.Message, verb)
	} else {
		fmt.Fprintf(&preview, "*Draft*\n\n%s\n\nWhich client?\n", draft.Message)
		for i, c := range draft.Choices {
			fmt.Fprintf(&preview, "%d. %s", i+1, c.label())
			if !c.usable() {
				preview.WriteString(" (check number)")
			}
			preview.WriteByte('\n')
		}
		fmt.Fprintf(&preview, "\nReply with a number within 30 minutes to %s this draft to that client, or “cancel”.", verb)
	}
	return preview.String(), nil
}

func (s *Service) confirmClientDraft(ctx context.Context, tx *sql.Tx, source, seq int64, sender, body string) (string, error) {
	var requester, choices, status string
	var due, expires int64
	err := tx.QueryRowContext(ctx, `SELECT i.sender,d.choices,d.status,d.due_at,d.expires_at
		FROM client_drafts d JOIN inbox i ON i.seq=d.inbox_seq WHERE d.inbox_seq=?`, source).
		Scan(&requester, &choices, &status, &due, &expires)
	if err != nil {
		return "", err
	}
	admin, err := requesterIsAdmin(ctx, tx, requester, sender)
	if errors.Is(err, sql.ErrNoRows) {
		return "Only the person who requested this draft can confirm or cancel it.", nil
	}
	if err != nil || !admin {
		return clientAdminOnly, err
	}
	input := strings.ToLower(strings.Trim(strings.TrimSpace(body), " .!"))
	cancel := input == "cancel" || input == "no" || input == "discard"
	if cancel && (status == "pending" || status == "queued") {
		_, err = tx.ExecContext(ctx, `UPDATE client_drafts SET status='cancelled',retry_at=NULL WHERE inbox_seq=?`, source)
		return "Cancelled. I won't send this message.", err
	}
	if status != "pending" {
		return "That draft has already been handled.", nil
	}
	now := time.Now().Unix()
	if expires <= now || due != 0 && due <= now {
		return "This draft has expired. Please request a new one.", nil
	}
	var matches []clientTarget
	if err := json.Unmarshal([]byte(choices), &matches); err != nil {
		return "", err
	}
	index := 1
	if len(matches) == 1 {
		if !(input == "send" || input == "yes" || input == "confirm" || input == "ok" || input == "send it" || due != 0 && input == "schedule") {
			return "Reply to the original draft with “yes” to confirm or “cancel” to discard.", nil
		}
	} else {
		index, err = strconv.Atoi(input)
		if err != nil || index <= 0 || index > len(matches) || strconv.Itoa(index) != input {
			return "Reply to the original draft with a listed number to confirm or “cancel” to discard.", nil
		}
	}
	selected := matches[index-1]
	if !selected.usable() {
		return clientNumberNeeded, nil
	}
	if valid, err := selected.current(ctx, tx); err != nil || !valid {
		return clientChanged, err
	}
	// Freeze the selected recipient and message ID in the same commit as the confirmation.
	target, err := json.Marshal([]clientTarget{selected})
	if err != nil {
		return "", err
	}
	_, err = tx.ExecContext(ctx, `UPDATE client_drafts SET status='queued',choices=?,confirmation_seq=?,send_id=?,retry_at=?
		WHERE inbox_seq=? AND status='pending'`, string(target), seq, s.Sender.NewMessageID(), max(now, due), source)
	if err != nil || due == 0 {
		return "", err
	}
	return fmt.Sprintf("Scheduled for %s on %s. Reply “cancel” to the original draft to stop it.", selected.Name, s.clientTime(due)), nil
}

func (c clientTarget) current(ctx context.Context, db personQuery) (bool, error) {
	var valid bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM clients WHERE id=? AND name=? AND company=? AND whatsapp=?)`, c.ID, c.Name, c.Company, c.Phone).Scan(&valid)
	return valid, err
}

// Dispatch only explicit confirmations. The worker shares the group send lock
// with revocation, cancellation and edits to the saved destination.
func (s *Service) sendClientMessage(ctx context.Context) (bool, error) {
	s.sends.Lock()
	defer s.sends.Unlock()
	var source, confirmation, due int64
	var attempts int
	var sender, id, message, choices string
	err := s.DB.QueryRowContext(ctx, `SELECT d.inbox_seq,d.confirmation_seq,d.due_at,d.attempts,i.sender,d.send_id,d.message,d.choices
		FROM client_drafts d JOIN inbox i ON i.seq=d.inbox_seq JOIN channels c ON c.jid=i.channel
		WHERE d.status='queued' AND d.retry_at<=?1 AND d.due_at<=?1 AND c.personal=0 AND c.approved=1 AND c.present=1
		AND (SELECT value FROM settings WHERE name='paused')=0
		ORDER BY d.retry_at,d.inbox_seq LIMIT 1`, time.Now().Unix()).Scan(&source, &confirmation, &due, &attempts, &sender, &id, &message, &choices)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var targets []clientTarget
	if err := json.Unmarshal([]byte(choices), &targets); err != nil {
		return false, err
	}
	if len(targets) != 1 {
		return false, errors.New("invalid confirmed client selection")
	}
	target := targets[0]
	admin, err := isAdmin(ctx, s.DB, sender)
	if err != nil {
		return false, err
	}
	current, err := target.current(ctx, s.DB)
	if err != nil {
		return false, err
	}
	status, reply := "failed", ""
	switch {
	case !admin:
		reply = "Client message cancelled. The requester no longer has the Admin role."
	case !current || !target.usable():
		reply = "Client message cancelled. " + clientChanged
	case s.deliver(ctx, strings.TrimPrefix(target.Phone, "+")+"@s.whatsapp.net", id, message, nil):
		status = "sent"
		if due == 0 {
			reply = "Sent to " + target.Name + "."
		}
	case ctx.Err() != nil:
		return false, ctx.Err()
	case attempts < 2:
		_, err = s.DB.ExecContext(ctx, `UPDATE client_drafts SET attempts=attempts+1,retry_at=? WHERE inbox_seq=?`, nextAttempt(attempts), source)
		return true, err
	default:
		reply = "WhatsApp couldn't confirm delivery to " + target.Name + ". Check the chat before trying again."
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `UPDATE client_drafts SET status=?,retry_at=NULL WHERE inbox_seq=?`, status, source); err != nil {
		return false, err
	}
	if status == "sent" {
		sentAt := time.Now().Unix()
		if _, err = tx.ExecContext(ctx, `INSERT INTO client_deliveries(draft_seq,phone,sent_at) VALUES (?,?,?)`,
			source, target.Phone, sentAt); err != nil {
			return false, err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO client_history(client_id,message_id,at,body,status,draft_seq)
			VALUES(?,?,?,?,'sent',?) ON CONFLICT(client_id,message_id) DO UPDATE SET draft_seq=excluded.draft_seq`,
			target.ID, id, sentAt, message, source); err != nil {
			return false, err
		}
	}
	if reply != "" {
		_, err = tx.ExecContext(ctx, `UPDATE inbox SET answer_text=?,reply=?,reply_id=?,retry_at=?,attempts=0 WHERE seq=?`,
			reply, reply, s.Sender.NewMessageID(), time.Now().Unix(), confirmation)
		if err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

type ClientReminder struct {
	Name, Message string
	DueAt         int64
}

func (s *Service) ClientReminders(ctx context.Context) ([]ClientReminder, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT json_extract(choices,'$[0].Name'),message,due_at FROM client_drafts
		WHERE status='queued' AND due_at>0 ORDER BY due_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []ClientReminder
	for rows.Next() {
		var r ClientReminder
		if err := rows.Scan(&r.Name, &r.Message, &r.DueAt); err != nil {
			return nil, err
		}
		result = append(result, r)
	}
	return result, rows.Err()
}
