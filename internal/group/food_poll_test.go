package group

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

const crewJID = "100@g.us"

type postedFoodPoll struct {
	channel, id, title string
	closes             time.Time
	secret             []byte
}

type foodPollTestTransport struct {
	posts       []postedFoodPoll
	members     map[string]string
	err         error
	syncPending bool
}

func (f *foodPollTestTransport) FoodPollSyncPending() bool { return f.syncPending }

func (f *foodPollTestTransport) SendFoodPoll(_ context.Context, channel, _ string, id, title string, closes time.Time, secret []byte) error {
	f.posts = append(f.posts, postedFoodPoll{channel, id, title, closes, secret})
	return f.err
}

func (f *foodPollTestTransport) FoodPollMembers(context.Context, string, string) (map[string]string, error) {
	return f.members, nil
}

func TestFoodPollCalendar(t *testing.T) {
	for _, tc := range []struct {
		postOn, title string
	}{
		{"2026-11-06", "Food for 7th Nov, Sat"},
		{"2026-11-13", ""}, // Second Saturday.
		{"2026-11-20", "Food for 21st Nov, Sat"},
		{"2026-11-27", ""}, // Fourth Saturday.
		{"2026-11-28", ""}, // Sunday is a holiday.
		{"2026-11-29", "Food for 30th Nov, Mon"},
		{"2026-11-30", "Food for 1st Dec, Tue"},
		{"2026-12-10", "Food for 11th Dec, Fri"},
		{"2027-01-29", "Food for 30th Jan, Sat"}, // Fifth Saturday.
		{"2027-04-30", "Food for 1st May, Sat"},  // First Saturday after a month boundary.
	} {
		next := pollTestTime(t, time.UTC, tc.postOn, "09:00").AddDate(0, 0, 1)
		var title string
		if foodPollWorkday(next) {
			title = foodPollTitle(next)
		}
		if title != tc.title {
			t.Errorf("%s posted %q, want %q", tc.postOn, title, tc.title)
		}
	}
}

func TestFoodPollCutoffAndTargetedReminder(t *testing.T) {
	s, sender, _ := testService(t)
	s.Location = time.FixedZone("IST", 5*60*60+30*60)
	addFoodPollTestGroup(t, s, crewJID, foodPollGroup, true)
	const otherGroup = "200@g.us"
	addFoodPollTestGroup(t, s, otherGroup, "Another group", true)
	transport := &foodPollTestTransport{members: map[string]string{
		"missing@lid": "missing@lid", "missing@s.whatsapp.net": "missing@lid",
		"voted@lid": "voted@lid", "voted@s.whatsapp.net": "voted@lid",
		"withdrawn@lid": "withdrawn@lid", "withdrawn@s.whatsapp.net": "withdrawn@lid",
		"too-old@lid": "too-old@lid", "only-other@lid": "only-other@lid",
	}}
	tick := func(day, clock string) {
		t.Helper()
		if err := s.FoodPolls(t.Context(), transport, pollTestTime(t, s.Location, day, clock).UTC()); err != nil {
			t.Fatal(err)
		}
	}
	vote := func(channel, pollID, voter, day, clock string, meals uint8) {
		t.Helper()
		stamp := pollTestTime(t, s.Location, day, clock)
		if err := s.RecordFoodPollVote(t.Context(), FoodPollVote{
			Channel: channel, PollID: pollID, Voter: voter, EventID: clock, Meals: meals, Time: stamp,
		}); err != nil {
			t.Fatal(err)
		}
	}

	tick("2026-12-02", "09:00")
	vote(crewJID, transport.posts[0].id, "too-old@lid", "2026-12-02", "10:00", 1)
	tick("2026-12-03", "09:00")
	previous := transport.posts[1]
	for _, voter := range []string{"missing@s.whatsapp.net", "voted@s.whatsapp.net", "gone@lid", "withdrawn@lid"} {
		vote(crewJID, previous.id, voter, "2026-12-03", "10:00", 3)
	}
	vote(otherGroup, previous.id, "only-other@lid", "2026-12-03", "10:00", 7)
	tick("2026-12-04", "09:00")
	vote(crewJID, transport.posts[2].id, "missing@lid", "2026-12-04", "10:00", 3)

	tick("2026-12-07", "08:59")
	if len(transport.posts) != 3 {
		t.Fatal("posted before 9 AM")
	}
	tick("2026-12-07", "09:00")
	tick("2026-12-07", "09:01")
	if len(transport.posts) != 4 {
		t.Fatalf("posted %d times, want 4", len(transport.posts))
	}
	today := transport.posts[3]
	noon := pollTestTime(t, s.Location, "2026-12-07", "12:00")
	if today.channel != crewJID || today.title != "Food for 8th Dec, Tue" || !today.closes.Equal(noon) {
		t.Fatalf("unexpected poll: %+v", today)
	}
	for _, tc := range []struct {
		channel, id string
		at          time.Time
		want        bool
	}{
		{crewJID, today.id, noon.Add(-time.Second), true},
		{crewJID, today.id, noon, false},
		{otherGroup, today.id, noon.Add(-time.Second), false},
		{crewJID, "different-poll", noon.Add(-time.Second), false},
	} {
		tracked, err := s.TracksFoodPoll(t.Context(), tc.channel, tc.id, tc.at)
		if err != nil || tracked != tc.want {
			t.Fatalf("tracking returned %v, %v for %s %s", tracked, err, tc.channel, tc.id)
		}
	}
	vote(crewJID, today.id, "voted@lid", "2026-12-07", "10:00", 7)
	vote(crewJID, today.id, "voted@lid", "2026-12-07", "09:59", 0) // Older update arrives late.
	vote(crewJID, today.id, "withdrawn@s.whatsapp.net", "2026-12-07", "10:00", 2)
	vote(crewJID, today.id, "withdrawn@lid", "2026-12-07", "10:01", 0)
	tick("2026-12-07", "11:29")
	if len(sender.sent) != 0 {
		t.Fatal("sent a reminder too early")
	}
	tick("2026-12-07", "11:30")
	tick("2026-12-07", "11:31")
	transport.syncPending = true
	tick("2026-12-07", "12:00")
	if len(sender.sent) != 1 || sender.sent[0].chat != crewJID || !strings.Contains(sender.sent[0].text, "before noon") ||
		!slices.Equal(sender.sent[0].mentions, []string{"missing@lid", "withdrawn@lid"}) {
		t.Fatalf("unexpected reminders: %+v", sender.sent)
	}
	vote(crewJID, today.id, "voted@lid", "2026-12-07", "11:59", 5)
	vote(crewJID, today.id, "voted@lid", "2026-12-07", "12:00", 1)
	vote(crewJID, today.id, "new@lid", "2026-12-07", "11:59", 3)
	var meals uint8
	err := s.DB.QueryRowContext(t.Context(), `SELECT meals FROM food_poll_votes WHERE channel=? AND poll_id=? AND voter=?`,
		crewJID, today.id, "voted@lid").Scan(&meals)
	if err != nil || meals != 5 {
		t.Fatalf("expected last pre-noon vote, got %d (%v)", meals, err)
	}
	transport.syncPending = false
	tick("2026-12-07", "12:01")
	tick("2026-12-07", "12:02")
	const tally = "8 Dec 2026, Tuesday\nBreakfast: 2\nLunch: 1\nDinner: 1"
	if len(sender.sent) != 2 || sender.sent[1].chat != crewJID || sender.sent[1].text != tally || len(sender.sent[1].mentions) != 0 {
		t.Fatalf("unexpected poll totals: %+v", sender.sent)
	}
}

func TestFoodPollRetriesAndStaysBoundToApprovedGroup(t *testing.T) {
	s, _, _ := testService(t)
	ctx := t.Context()
	const otherGroup = "200@g.us"
	addFoodPollTestGroup(t, s, crewJID, foodPollGroup, false)
	addFoodPollTestGroup(t, s, otherGroup, foodPollGroup, false)
	transport := &foodPollTestTransport{}
	postAt := pollTestTime(t, s.Location, "2026-12-07", "09:00")
	tick := func(at time.Time) error { return s.FoodPolls(ctx, transport, at) }
	approve := func(channel string, approved bool) {
		t.Helper()
		if err := s.SetApproval(ctx, channel, approved); err != nil {
			t.Fatal(err)
		}
	}
	if err := tick(postAt); err != nil || len(transport.posts) != 0 {
		t.Fatalf("posted to an unapproved group: %+v (%v)", transport.posts, err)
	}
	approve(crewJID, true)
	approve(otherGroup, true)
	if err := tick(postAt); err != nil || len(transport.posts) != 0 {
		t.Fatalf("posted with ambiguous group name: %+v (%v)", transport.posts, err)
	}
	approve(otherGroup, false)
	transport.err = errors.New("offline during send")
	if err := tick(postAt); !errors.Is(err, transport.err) {
		t.Fatalf("failed send returned %v", err)
	}
	transport.err = nil
	if err := tick(postAt.Add(time.Minute)); err != nil || len(transport.posts) != 2 {
		t.Fatalf("retry failed: %+v (%v)", transport.posts, err)
	}
	first, second := transport.posts[0], transport.posts[1]
	if first.id != second.id || len(first.secret) != 32 || !bytes.Equal(first.secret, second.secret) {
		t.Fatal("retry changed the poll identity or encryption secret")
	}
	approve(crewJID, false)
	approve(otherGroup, true)
	if err := tick(postAt.AddDate(0, 0, 1)); err != nil || len(transport.posts) != 2 {
		t.Fatalf("switched to a different same-name group: %+v (%v)", transport.posts, err)
	}
}

func TestManualFoodPollUsesApprovedCrewWithoutAffectingSchedule(t *testing.T) {
	s, _, _ := testService(t)
	ctx := t.Context()
	const otherGroup = "200@g.us"
	addFoodPollTestGroup(t, s, crewJID, foodPollGroup, false)
	addFoodPollTestGroup(t, s, otherGroup, "Another group", true)
	transport := &foodPollTestTransport{}
	if err := s.SendTestFoodPoll(ctx, transport); !errors.Is(err, ErrFoodPollGroup) || len(transport.posts) != 0 {
		t.Fatalf("test poll went past the group approval check: %v, %+v", err, transport.posts)
	}
	if err := s.SetApproval(ctx, crewJID, true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetPaused(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := s.SendTestFoodPoll(ctx, transport); !errors.Is(err, ErrFoodPollPaused) || len(transport.posts) != 0 {
		t.Fatalf("test poll went past the pause check: %v, %+v", err, transport.posts)
	}
	if err := s.SetPaused(ctx, false); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if err := s.SendTestFoodPoll(ctx, transport); err != nil || len(transport.posts) != 1 {
		t.Fatalf("could not send one test poll: %v, %+v", err, transport.posts)
	}
	post := transport.posts[0]
	if post.channel != crewJID || !strings.HasPrefix(post.title, "TEST") || post.id == "" || len(post.secret) != 32 ||
		post.closes.Before(started.Add(10*time.Minute)) || post.closes.After(time.Now().Add(10*time.Minute)) {
		t.Fatalf("unexpected test poll: %+v", post)
	}
	var bound, scheduled int
	err := s.DB.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM food_poll_group), (SELECT COUNT(*) FROM food_polls)`).Scan(&bound, &scheduled)
	if err != nil || bound != 0 || scheduled != 0 {
		t.Fatalf("test poll changed schedule state: %v, binding %d, scheduled polls %d", err, bound, scheduled)
	}
	if tracked, err := s.TracksFoodPoll(ctx, post.channel, post.id, time.Now()); err != nil || tracked {
		t.Fatalf("would track votes in the test poll: %v, %v", tracked, err)
	}
}

func pollTestTime(t *testing.T, location *time.Location, date, clock string) time.Time {
	t.Helper()
	value, err := time.ParseInLocation("2006-01-02 15:04", date+" "+clock, location)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func addFoodPollTestGroup(t *testing.T, s *Service, channel, name string, approved bool) {
	t.Helper()
	if err := s.ObserveGroup(t.Context(), channel, name, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.ExecContext(t.Context(), `UPDATE channels SET approved=? WHERE jid=?`, approved, channel); err != nil {
		t.Fatal(err)
	}
}
