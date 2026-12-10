package group

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

const foodPollGroup = "ZIQX Crew"

var (
	ErrFoodPollOffline = errors.New("WhatsApp is offline")
	ErrFoodPollPaused  = errors.New("the assistant is paused")
	ErrFoodPollGroup   = errors.New("no eligible approved ZIQX Crew group")
)

func foodPollOptions(includesTea bool) []string {
	if includesTea {
		return []string{"Breakfast", "Morning Tea", "Lunch", "Evening Tea", "Dinner"}
	}
	return []string{"Breakfast", "Lunch", "Dinner"}
}

const foodPollTeaColumn = `includes_tea INTEGER NOT NULL DEFAULT 0 CHECK (includes_tea IN (0, 1))`

const foodPollVotesColumns = `(
    channel TEXT NOT NULL,
    poll_id TEXT NOT NULL,
    voter TEXT NOT NULL,
    meals INTEGER NOT NULL CHECK (meals BETWEEN 0 AND 31),
    sent_at INTEGER NOT NULL,
    sender_time INTEGER NOT NULL,
    event_id TEXT NOT NULL,
    PRIMARY KEY (channel, poll_id, voter),
    FOREIGN KEY (channel, poll_id) REFERENCES food_polls(channel, message_id)
)`

const foodPollSchema = `
CREATE TABLE IF NOT EXISTS food_poll_group (
    id INTEGER PRIMARY KEY CHECK (id=1),
    channel TEXT NOT NULL REFERENCES channels(jid)
);
CREATE TABLE IF NOT EXISTS food_polls (
    channel TEXT NOT NULL REFERENCES channels(jid),
    day TEXT NOT NULL,
    message_id TEXT NOT NULL,
    secret BLOB NOT NULL,
    opens_at INTEGER NOT NULL,
    closes_at INTEGER NOT NULL,
    sent INTEGER NOT NULL DEFAULT 0,
    reminder_id TEXT NOT NULL,
    reminder_finished INTEGER NOT NULL DEFAULT 0,
    ` + foodPollTeaColumn + `,
    PRIMARY KEY (channel, day),
    UNIQUE (channel, message_id)
);
CREATE TABLE IF NOT EXISTS food_poll_votes ` + foodPollVotesColumns + `;
CREATE TABLE IF NOT EXISTS food_poll_results (
    channel TEXT NOT NULL,
    poll_id TEXT NOT NULL,
    message_id TEXT NOT NULL,
    body TEXT NOT NULL,
    sent INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (channel, poll_id),
    FOREIGN KEY (channel, poll_id) REFERENCES food_polls(channel, message_id)
);
`

func migrateFoodPollTea(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var hasTeaColumn bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pragma_table_info('food_polls') WHERE name='includes_tea')`).Scan(&hasTeaColumn)
	if err != nil || hasTeaColumn {
		return err
	}
	// Old polls keep the three options that their stored vote positions refer to.
	_, err = tx.ExecContext(ctx, `ALTER TABLE food_polls ADD COLUMN `+foodPollTeaColumn+`;
		ALTER TABLE food_poll_votes RENAME TO food_poll_votes_legacy;
		CREATE TABLE food_poll_votes `+foodPollVotesColumns+`;
		INSERT INTO food_poll_votes (channel, poll_id, voter, meals, sent_at, sender_time, event_id)
		SELECT channel, poll_id, voter, meals, sent_at, sender_time, event_id FROM food_poll_votes_legacy;
		DROP TABLE food_poll_votes_legacy;`)
	if err != nil {
		return err
	}
	return tx.Commit()
}

type FoodPollTransport interface {
	SendFoodPoll(ctx context.Context, channel, groupName, id, title string, closes time.Time, secret []byte, options []string) error
	FoodPollMembers(ctx context.Context, channel, groupName string) (map[string]string, error)
	FoodPollSyncPending() bool
}

type FoodPollVote struct {
	Channel, PollID, Voter, EventID string
	Time                            time.Time
	SenderTime                      int64
	Meals                           uint8 // One bit for each meal in poll order. Zero withdraws a vote.
}

// SendTestFoodPoll uses the live transport without creating a scheduled poll or tracking its votes.
func (s *Service) SendTestFoodPoll(ctx context.Context, transport FoodPollTransport) error {
	s.sends.Lock()
	defer s.sends.Unlock()
	if !s.Sender.Ready() {
		return ErrFoodPollOffline
	}
	paused, err := s.IsPaused(ctx)
	if err != nil {
		return err
	}
	if paused {
		return ErrFoodPollPaused
	}
	channel, err := s.foodPollChannel(ctx)
	if err != nil {
		return err
	}
	if channel == "" {
		return ErrFoodPollGroup
	}
	secret := make([]byte, 32)
	rand.Read(secret)
	return transport.SendFoodPoll(ctx, channel, foodPollGroup, s.Sender.NewMessageID(), "TEST — Food poll (practice only)", time.Now().Add(10*time.Minute), secret, foodPollOptions(true))
}

func (s *Service) TrackedFoodPollOptions(ctx context.Context, channel, id string, sentAt time.Time) ([]string, error) {
	var includesTea bool
	err := s.DB.QueryRowContext(ctx, `SELECT p.includes_tea FROM food_polls p JOIN channels c ON c.jid=p.channel
		WHERE p.channel=? AND p.message_id=? AND p.opens_at<=? AND p.closes_at>?
		AND c.approved=1 AND c.present=1 AND c.approved_since<=?`,
		channel, id, sentAt.Unix(), sentAt.Unix(), sentAt.Unix()).Scan(&includesTea)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return foodPollOptions(includesTea), nil
}

func (s *Service) RecordFoodPollVote(ctx context.Context, vote FoodPollVote) error {
	if vote.Voter == "" || vote.EventID == "" || vote.Meals >= 1<<len(foodPollOptions(true)) {
		return nil
	}
	sentAt := vote.Time.Unix()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `INSERT INTO food_poll_votes (channel, poll_id, voter, meals, sent_at, sender_time, event_id)
		SELECT p.channel, p.message_id, ?, ?, ?, ?, ? FROM food_polls p JOIN channels c ON c.jid=p.channel
		WHERE p.channel=? AND p.message_id=? AND p.opens_at<=? AND p.closes_at>?
		AND c.approved=1 AND c.present=1 AND c.approved_since<=?
		AND (p.includes_tea=1 OR ? < 8)
		ON CONFLICT(channel, poll_id, voter) DO UPDATE SET
			meals=excluded.meals, sent_at=excluded.sent_at, sender_time=excluded.sender_time, event_id=excluded.event_id
		WHERE (excluded.sent_at, excluded.sender_time, excluded.event_id) > (sent_at, sender_time, event_id)`,
		vote.Voter, vote.Meals, sentAt, vote.SenderTime, vote.EventID, vote.Channel, vote.PollID, sentAt, sentAt, sentAt, vote.Meals)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count > 0 {
		if err := s.observePerson(ctx, tx, vote.Voter, ""); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func foodPollTitle(day time.Time) string {
	suffix := "th"
	if day.Day()/10 != 1 {
		switch day.Day() % 10 {
		case 1:
			suffix = "st"
		case 2:
			suffix = "nd"
		case 3:
			suffix = "rd"
		}
	}
	return fmt.Sprintf("Food for %d%s %s", day.Day(), suffix, day.Format("Jan, Mon"))
}

func foodPollWorkday(day time.Time) bool {
	if day.Weekday() == time.Sunday {
		return false
	}
	week := (day.Day()-1)/7 + 1
	return day.Weekday() != time.Saturday || week != 2 && week != 4
}

// FoodPolls runs once per minute so a disconnect can be retried within the same poll window.
func (s *Service) FoodPolls(ctx context.Context, transport FoodPollTransport, now time.Time) error {
	now = now.In(s.Location)
	year, month, day := now.Date()
	nextDay := now.AddDate(0, 0, 1)
	opens := time.Date(year, month, day, 9, 0, 0, 0, s.Location)
	closes := time.Date(year, month, day, 12, 0, 0, 0, s.Location)
	if !foodPollWorkday(nextDay) || now.Before(opens) || !s.Sender.Ready() {
		return nil
	}

	reminderTime := closes.Add(-30 * time.Minute)
	deadline := time.Date(year, month, day+1, 0, 0, 0, 0, s.Location)
	if now.Before(reminderTime) {
		deadline = reminderTime
	} else if now.Before(closes) {
		deadline = closes
	}
	ctx, cancel := context.WithTimeout(ctx, deadline.Sub(now))
	defer cancel()
	s.sends.Lock()
	defer s.sends.Unlock()
	paused, err := s.IsPaused(ctx)
	if err != nil || paused {
		return err
	}
	channel, err := s.foodPollChannel(ctx)
	if err != nil || channel == "" {
		return err
	}
	// Keep the schedule tied to its original approved group even if another group takes its name.
	if _, err := s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO food_poll_group (id, channel) VALUES (1, ?)`, channel); err != nil {
		return err
	}
	if now.Before(reminderTime) {
		return s.postFoodPoll(ctx, transport, channel, foodPollTitle(nextDay), opens, closes)
	}
	if now.Before(closes) {
		return s.remindFoodPollVoters(ctx, transport, channel, opens)
	}
	if transport.FoodPollSyncPending() {
		return nil
	}
	return s.sendFoodPollResults(ctx, transport, channel, opens.Format(time.DateOnly), nextDay, now)
}

func (s *Service) sendFoodPollResults(ctx context.Context, transport FoodPollTransport, channel, day string, foodDay, now time.Time) error {
	var pollID string
	var messageID, body sql.NullString
	var sent, includesTea bool
	err := s.DB.QueryRowContext(ctx, `SELECT p.message_id, r.message_id, r.body, COALESCE(r.sent,0), p.includes_tea
		FROM food_polls p LEFT JOIN food_poll_results r ON r.channel=p.channel AND r.poll_id=p.message_id
		WHERE p.channel=? AND p.day=? AND p.sent=1 AND p.closes_at<=?`, channel, day, now.Unix()).Scan(&pollID, &messageID, &body, &sent, &includesTea)
	if errors.Is(err, sql.ErrNoRows) || sent {
		return nil
	}
	if err != nil {
		return err
	}
	members, err := transport.FoodPollMembers(ctx, channel, foodPollGroup)
	if err != nil || transport.FoodPollSyncPending() {
		return err
	}
	if !messageID.Valid {
		body.String, err = s.foodPollResultText(ctx, channel, pollID, foodDay, members, foodPollOptions(includesTea))
		if err != nil {
			return err
		}
		messageID.String = s.Sender.NewMessageID()
		if _, err := s.DB.ExecContext(ctx, `INSERT INTO food_poll_results (channel, poll_id, message_id, body) VALUES (?, ?, ?, ?)`,
			channel, pollID, messageID.String, body.String); err != nil {
			return err
		}
	}
	if err := s.Sender.Send(ctx, channel, messageID.String, body.String, nil); err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `UPDATE food_poll_results SET sent=1 WHERE channel=? AND poll_id=?`, channel, pollID)
	return err
}

func (s *Service) foodPollResultText(ctx context.Context, channel, pollID string, foodDay time.Time, members map[string]string, options []string) (string, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT voter, meals FROM food_poll_votes WHERE channel=? AND poll_id=?
		ORDER BY sent_at DESC, sender_time DESC, event_id DESC`, channel, pollID)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	counts := make([]int, len(options))
	seen := make(map[string]bool)
	for rows.Next() {
		var voter string
		var meals uint8
		if err := rows.Scan(&voter, &meals); err != nil {
			return "", err
		}
		if member := members[voter]; member != "" {
			voter = member
		}
		if seen[voter] {
			continue
		}
		seen[voter] = true
		for i := range options {
			if meals&(1<<i) != 0 {
				counts[i]++
			}
		}
	}
	var text strings.Builder
	text.WriteString(foodDay.Format("2 Jan 2006, Monday"))
	for i, meal := range options {
		fmt.Fprintf(&text, "\n%s: %d", meal, counts[i])
	}
	return text.String(), rows.Err()
}

func (s *Service) foodPollChannel(ctx context.Context) (string, error) {
	var channel string
	err := s.DB.QueryRowContext(ctx, `SELECT CASE WHEN COUNT(*)=1 THEN MIN(c.jid) ELSE '' END
		FROM channels c LEFT JOIN food_poll_group f ON f.id=1
		WHERE c.name=? AND c.approved=1 AND c.present=1 AND c.personal=0 AND c.jid LIKE '%@g.us'
		AND (f.channel IS NULL OR f.channel=c.jid)`, foodPollGroup).Scan(&channel)
	return channel, err
}

func (s *Service) postFoodPoll(ctx context.Context, transport FoodPollTransport, channel, title string, opens, closes time.Time) error {
	day := opens.Format(time.DateOnly)
	var id string
	var secret []byte
	var sent, includesTea bool
	err := s.DB.QueryRowContext(ctx, `SELECT message_id, secret, sent, includes_tea FROM food_polls WHERE channel=? AND day=?`, channel, day).Scan(&id, &secret, &sent, &includesTea)
	if errors.Is(err, sql.ErrNoRows) {
		id, secret = s.Sender.NewMessageID(), make([]byte, 32)
		rand.Read(secret)
		includesTea = true
		_, err = s.DB.ExecContext(ctx, `INSERT INTO food_polls (channel, day, message_id, secret, opens_at, closes_at, reminder_id, includes_tea)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, channel, day, id, secret, opens.Unix(), closes.Unix(), s.Sender.NewMessageID(), includesTea)
	}
	if err != nil || sent {
		return err
	}
	if err := transport.SendFoodPoll(ctx, channel, foodPollGroup, id, title, closes, secret, foodPollOptions(includesTea)); err != nil {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `UPDATE food_polls SET sent=1 WHERE channel=? AND day=?`, channel, day)
	return err
}

func (s *Service) remindFoodPollVoters(ctx context.Context, transport FoodPollTransport, channel string, opens time.Time) error {
	day := opens.Format(time.DateOnly)
	var reminderID string
	var hasRecentVotes bool
	err := s.DB.QueryRowContext(ctx, `SELECT reminder_id, EXISTS (
		SELECT 1 FROM food_polls p JOIN food_poll_votes v ON p.channel=v.channel AND p.message_id=v.poll_id
		WHERE v.channel=? AND p.day>=? AND p.day<? AND v.meals>0
	) FROM food_polls WHERE channel=? AND day=? AND sent=1 AND reminder_finished=0`,
		channel, opens.AddDate(0, 0, -4).Format(time.DateOnly), day, channel, day).Scan(&reminderID, &hasRecentVotes)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if hasRecentVotes {
		members, err := transport.FoodPollMembers(ctx, channel, foodPollGroup)
		if err != nil {
			return err
		}
		mentions, err := s.missingFoodPollVoters(ctx, channel, opens, members)
		if err != nil {
			return err
		}
		if len(mentions) > 0 {
			if err := s.Sender.Send(ctx, channel, reminderID, "Quick reminder to vote in tomorrow’s food poll before noon!", mentions); err != nil {
				return err
			}
		}
	}
	_, err = s.DB.ExecContext(ctx, `UPDATE food_polls SET reminder_finished=1 WHERE channel=? AND day=?`, channel, day)
	return err
}

func (s *Service) missingFoodPollVoters(ctx context.Context, channel string, opens time.Time, members map[string]string) ([]string, error) {
	day := opens.Format(time.DateOnly)
	rows, err := s.DB.QueryContext(ctx, `SELECT p.day, v.voter, v.meals
		FROM food_poll_votes v JOIN food_polls p ON p.channel=v.channel AND p.message_id=v.poll_id
		WHERE p.channel=? AND p.day BETWEEN ? AND ?
		ORDER BY v.sent_at DESC, v.sender_time DESC, v.event_id DESC`, channel, opens.AddDate(0, 0, -4).Format(time.DateOnly), day)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	recent, voted := make(map[string]bool), make(map[string]bool)
	type voteKey struct{ day, member string }
	seen := make(map[voteKey]bool)
	for rows.Next() {
		var pollDay, voter string
		var meals uint8
		if err := rows.Scan(&pollDay, &voter, &meals); err != nil {
			return nil, err
		}
		mention := members[voter]
		key := voteKey{pollDay, mention}
		if mention == "" || seen[key] {
			continue
		}
		seen[key] = true
		if meals == 0 {
			continue
		}
		if pollDay == day {
			voted[mention] = true
		} else {
			recent[mention] = true
		}
	}
	var mentions []string
	for mention := range recent {
		if !voted[mention] {
			mentions = append(mentions, mention)
		}
	}
	sort.Strings(mentions)
	return mentions, rows.Err()
}
