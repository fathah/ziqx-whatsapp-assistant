package group

import (
	"context"
	"strings"
	"testing"
	"time"
)

const fakeMeetLink = "https://meet.google.com/abc-defg-hij"

type fakeCalendar struct {
	scheduled []time.Time
	eventIDs  []string
	deleted   []string
}

func (c *fakeCalendar) Schedule(_ context.Context, id string, start, end time.Time) (string, error) {
	c.scheduled, c.eventIDs = append(c.scheduled, start), append(c.eventIDs, id)
	if end.Sub(start) != meetingDuration {
		panic("unexpected meeting duration")
	}
	return fakeMeetLink, nil
}

func (c *fakeCalendar) Unschedule(_ context.Context, id string) error {
	c.deleted = append(c.deleted, id)
	return nil
}

func TestMeetingRepliesRescheduleAndHoldCalendarAndReminders(t *testing.T) {
	s, sender, _ := testService(t)
	ctx := t.Context()
	const chat, other = "123@g.us", "456@g.us"
	addFoodPollTestGroup(t, s, chat, "Crew", true)
	addFoodPollTestGroup(t, s, other, "Projects", true)
	calendar := &fakeCalendar{}
	s.Calendar, s.AI = calendar, nil

	enqueue := func(channel, id, text, replyTo string) {
		t.Helper()
		if err := s.Enqueue(ctx, Message{Channel: channel, Sender: "222@lid", ID: id, Body: text, Time: time.Now(),
			ReplyTo: replyTo, RequireBotReply: replyTo != ""}); err != nil {
			t.Fatal(err)
		}
	}
	work := func(fn func(context.Context) (bool, error)) {
		t.Helper()
		if worked, err := fn(ctx); err != nil || !worked {
			t.Fatalf("worker: %v (%v)", worked, err)
		}
	}
	reply := func(expected string) string {
		t.Helper()
		work(s.sendMeetingMessage)
		msg := sender.sent[len(sender.sent)-1]
		if msg.chat != chat || !strings.Contains(msg.text, expected) {
			t.Fatalf("unexpected meeting reply: %+v", msg)
		}
		return msg.id
	}
	enqueue(chat, "create", "scehdule a meeting for tomorrow 1pm", "")
	work(s.process)
	work(s.syncMeeting)
	confirmation := reply("Google Meet scheduled")
	if !strings.Contains(sender.sent[len(sender.sent)-1].text, "Join: "+fakeMeetLink) {
		t.Fatal("the group confirmation did not include the Meet link")
	}
	start := calendar.scheduled[0]
	if start.Hour() != 13 || start.Day() != time.Now().UTC().AddDate(0, 0, 1).Day() {
		t.Fatalf("wrong start: %s", start)
	}
	reminders, err := s.MeetingReminders(ctx)
	if err != nil || len(reminders) != 2 || reminders[0].DueAt != start.Add(-10*time.Minute).Unix() || reminders[1].DueAt != start.Unix() {
		t.Fatalf("wrong meeting reminders: %+v (%v)", reminders, err)
	}
	enqueue(other, "cross-group", "hold it for now", confirmation)
	if work, err := s.process(ctx); err != nil || work {
		t.Fatalf("cross-group reply was queued: %v (%v)", work, err)
	}

	if _, err := s.DB.ExecContext(ctx, `UPDATE meeting_messages SET retry_at=? WHERE kind='advance'`, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	advance := reply("Google Meet starts at")
	enqueue(chat, "move", "reschedule to 2pm", advance)
	work(s.process)
	work(s.syncMeeting)
	reply("Google Meet rescheduled")
	reminders, err = s.MeetingReminders(ctx)
	if err != nil || len(reminders) != 2 || reminders[1].StartsAt != start.Add(time.Hour).Unix() || calendar.eventIDs[0] != calendar.eventIDs[1] {
		t.Fatalf("wrong rescheduled calendar or reminders: %+v, %+v (%v)", calendar, reminders, err)
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE meeting_messages SET retry_at=? WHERE kind='start' AND retry_at IS NOT NULL`, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	atTime := reply("Google Meet is starting now")
	enqueue(chat, "hold", "hold it for now", atTime)
	work(s.process)
	work(s.syncMeeting)
	held := reply("Meeting on hold")
	reminders, err = s.MeetingReminders(ctx)
	if err != nil || len(reminders) != 0 || len(calendar.deleted) != 1 || calendar.deleted[0] != calendar.eventIDs[0] {
		t.Fatalf("hold left a Calendar event or reminder: %+v, %+v (%v)", calendar, reminders, err)
	}
	enqueue(chat, "resume", "tomorrow 3pm", held)
	work(s.process)
	work(s.syncMeeting)
	reply("Google Meet rescheduled")
	if calendar.eventIDs[2] == calendar.eventIDs[0] || calendar.scheduled[2].Hour() != 15 {
		t.Fatalf("resumed meeting did not use a new event: %+v", calendar)
	}
}

func TestMeetingRequestWithTransposedSchedule(t *testing.T) {
	request := requestedMeeting("scehdule a meeting at 12pm", ReplyContext{})
	if request.action != "create" {
		t.Fatalf("misspelled meeting request was not routed to Calendar: %+v", request)
	}
	received := time.Date(2026, 12, 2, 11, 3, 0, 0, time.FixedZone("IST", 5*60*60+30*60))
	start, err := meetingTime(request.when, received, received)
	want := time.Date(2026, 12, 2, 12, 0, 0, 0, received.Location())
	if err != nil || !start.Equal(want) {
		t.Fatalf("meeting start: %s, want %s (%v)", start, want, err)
	}
	if reminder := requestedMeeting("schedule a meeting reminder at 12pm", ReplyContext{}); reminder.action != "" {
		t.Fatalf("an explicit reminder was routed to Calendar: %+v", reminder)
	}
}

func TestMeetingTimeDefaultsToTodayInConfiguredTimezone(t *testing.T) {
	loc, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		t.Fatal(err)
	}
	requestedAt := time.Date(2026, 12, 2, 10, 0, 0, 0, loc)
	for input, day := range map[string]int{"1pm": 2, "for tomorrow at 1 PM": 3} {
		got, err := meetingTime(input, requestedAt, requestedAt)
		if err != nil || got != time.Date(2026, 12, day, 13, 0, 0, 0, loc) {
			t.Fatalf("%q: got %s (%v)", input, got, err)
		}
	}
}
