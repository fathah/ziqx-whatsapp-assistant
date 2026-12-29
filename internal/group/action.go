package group

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type Kind string

const (
	AddClient       Kind = "add_client"
	ContactClient   Kind = "contact"
	RemindClient    Kind = "client_reminder"
	Create          Kind = "create"
	CreateReminder  Kind = "create_reminder"
	AnnualReminder  Kind = "annual_reminder"
	OneTimeReminder Kind = "one_time_reminder"
	RemindersList   Kind = "reminders"
	Chat            Kind = "chat"
	Ask             Kind = "ask"
	OutsideScope    Kind = "outside_scope"
	CancelReminder  Kind = "cancel_reminder"
	Memory          Kind = "memory"
	Reschedule      Kind = "reschedule"
	Reassign        Kind = "reassign"
	ChangePriority  Kind = "change_priority"
	Complete        Kind = "complete"
	List            Kind = "list"
)

type Action struct {
	Kind            Kind
	ClientName      string `json:",omitempty"`
	Title           string
	Titles          []string `json:",omitempty"`
	TaskID          int64
	TaskIDs         []int64 `json:",omitempty"`
	Priority        int
	RemindAt        string
	Query           string
	MonthDay        string
	TimeOfDay       string
	MissingSchedule string
	Recipients      []int
	AssignToSender  bool
	Payment         bool
	Reply           string
}

type Interpreter interface {
	Interpret(ctx context.Context, text string, reply ReplyContext, now time.Time, zone string, history []string, mentionCount int) (Action, error)
}

const DefaultTaskPriority = 4

func validTaskPriority(priority int) bool { return priority >= 1 && priority <= 5 }

func (s *Service) classifyTaskPriority(ctx context.Context, title string, quote ReplyContext, received time.Time) int {
	if classifier, ok := s.AI.(interface {
		ClassifyTaskPriority(context.Context, string, ReplyContext, time.Time) (int, error)
	}); ok {
		priority, err := classifier.ClassifyTaskPriority(ctx, title, quote, received)
		if err != nil && ctx.Err() == nil {
			s.Log.Warn("task priority classification unavailable", "error", err)
		}
		if err == nil && validTaskPriority(priority) {
			return priority
		}
	}
	return DefaultTaskPriority
}

func MentionLabel(index int) string { return fmt.Sprintf("[member %d]", index+1) }

var (
	ErrNoAction            = errors.New("no task action")
	ErrUnclear             = errors.New("unclear task request")
	ErrTextProviderMissing = errors.New("text provider is not configured")
	errInvalidTaskPriority = errors.New("Choose a priority from P1 to P5.")
	taskIDs                = regexp.MustCompile(`(?i)(?:#|\b(?:task|done|complete|remind|reminder|cancel)\s+)([1-9][0-9]*)\b`)
	reassignment           = regexp.MustCompile(`(?i)^(?:please\s+)?(reassign|assign|change|move)\s+(?:the\s+)?(?:task\s+)?#?([1-9][0-9]*)(?:\s+(.*))?$`)
	priorityChange         = regexp.MustCompile(`(?i)^(?:please )?(?:change|set) (?:the )?task #?([0-9]+) (?:priority )?to p([0-9]+)$`)
	priorityReply          = regexp.MustCompile(`(?i)^(?:please )?(?:set|change)(?: (?:this(?: task)?|it|(?:the )?priority))? (?:as|to) (p[0-9]+)$`)
	priorityTaskRequest    = regexp.MustCompile(`(?i)^((?:please\s+)?(?:add|create)\s+)(?:an?\s+)?p([0-9]+)\s+task(\s|:|$)`)
	priorityCode           = regexp.MustCompile(`(?i)^p([0-9]+)$`)
	memberTarget           = regexp.MustCompile(`^\[member ([1-9][0-9]*)\]`)
	memberSeparator        = regexp.MustCompile(`^(?:\s*,\s*(?:and\s+)?|\s+and\s+)`)
	missingTaskOwner       = regexp.MustCompile(`(?i)^(?:please\s+)?assign\s+(?:(?:a|the)\s+)?task\s+to\s+(?:remove|kick|notify|inform|call|message)\s+\[member [1-9][0-9]*\]$`)
	selfReminderRequest    = regexp.MustCompile(`(?i)^(?:(?:hey|hi),? )?(?:(?:can|could|would) you )?(?:please )?remind me to\b`)
	quotedTaskReference    = regexp.MustCompile(`(?i)^\s*(?:do|handle|finish|take care of)\s+(?:this|that|it)(?:[.!?,;:]*$|[,]?\s+(?:today|tonight|tomorrow|next|at|by|on|after|in|this|monday|tuesday|wednesday|thursday|friday|saturday|sunday)\b)`)
	quotedSelfAssignment   = regexp.MustCompile(assignmentPrefix + `(?:me ` + taskReference + `|` + taskReference + ` to me)` +
		`(?:,? ((?:today|tonight|tomorrow|next|at|by|on|after|in|this|monday|tuesday|wednesday|thursday|friday|saturday|sunday)\b.*|[0-9].*))?$`)
	taggedTaskAssignment = regexp.MustCompile(assignmentPrefix + `(\[member [1-9][0-9]*\].*?) to (.+)$`)
	selfTaskAssignment   = regexp.MustCompile(assignmentPrefix + `(?:(?:to )?me|(?:a |the )?task to me) to (.+)$`)
	quotedTaskBullet     = regexp.MustCompile(`^(?:[•●◦▪*–-]|[0-9]+[.)])\s+(.+)$`)
)

const assignmentPrefix = `(?i)^(?:(?:can|could|would) you )?(?:please )?assign `
const taskReference = `(?:these|those|this|that|them|it)(?: (?:tasks?|bugs?|items?))?`

func SelfReminderRequest(text string) bool {
	return selfReminderRequest.MatchString(strings.Join(strings.Fields(text), " "))
}

func UsesQuotedTask(text string) bool {
	text = strings.Join(strings.Fields(text), " ")
	request := selfReminderRequest.FindStringIndex(text)
	return request != nil && quotedTaskReference.MatchString(text[request[1]:]) || quotedAssignment(text) != nil
}

func quotedAssignment(text string) []string {
	return quotedSelfAssignment.FindStringSubmatch(strings.Trim(strings.Join(strings.Fields(text), " "), " .!?"))
}

func TaggedTaskAssignment(text string, mentionCount int) (string, []int) {
	parts := taggedTaskAssignment.FindStringSubmatch(strings.Join(strings.Fields(text), " "))
	if parts == nil {
		return "", nil
	}
	recipients, valid := taggedRecipients(strings.ToLower(parts[1]), mentionCount)
	if !valid {
		return "", nil
	}
	return parts[2], recipients
}

func SelfTaskAssignment(text string) string {
	if parts := selfTaskAssignment.FindStringSubmatch(strings.Join(strings.Fields(text), " ")); parts != nil {
		return parts[1]
	}
	return ""
}

func quotedTaskTitles(quote string) []string {
	var titles []string
	for line := range strings.SplitSeq(quote, "\n") {
		if bullet := quotedTaskBullet.FindStringSubmatch(strings.TrimSpace(line)); bullet != nil {
			titles = append(titles, strings.Join(strings.Fields(bullet[1]), " "))
		}
	}
	if len(titles) == 0 {
		titles = append(titles, strings.Join(strings.Fields(quote), " "))
	}
	return titles
}

const ReassignPrompt = "Who should take that task? Tag them here, or say “everyone.”"
const ReassignNumberPrompt = "Which task number should I update?"

func clarificationTaskNumber(text string) (int64, bool) {
	number := strings.TrimPrefix(strings.TrimSpace(text), "#")
	id, err := strconv.ParseInt(number, 10, 64)
	return id, err == nil && id > 0 && strconv.FormatInt(id, 10) == number
}

func TaskPriorityReplyCode(text string) string {
	parts := priorityReply.FindStringSubmatch(strings.Trim(strings.Join(strings.Fields(text), " "), " .!?"))
	if parts == nil {
		return ""
	}
	return parts[1]
}

func parsePriorityChange(text string) (Action, string) {
	parts := priorityChange.FindStringSubmatch(strings.Trim(strings.Join(strings.Fields(text), " "), " .!?"))
	if parts == nil {
		return Action{}, ""
	}
	id, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || id <= 0 {
		return Action{}, "Which task number should I update?"
	}
	priority, err := parseTaskPriority(parts[2])
	if err != nil {
		return Action{}, err.Error()
	}
	return Action{Kind: ChangePriority, TaskID: id, Priority: priority}, ""
}

func parseTaskPriority(digits string) (int, error) {
	priority, err := strconv.Atoi(digits)
	if err != nil || !validTaskPriority(priority) {
		return 0, errInvalidTaskPriority
	}
	return priority, nil
}

func parsePriorityTaskRequest(text string) (string, int, error) {
	trimmed := strings.TrimSpace(text)
	parts := priorityTaskRequest.FindStringSubmatch(trimmed)
	if parts == nil {
		return text, 0, nil
	}
	priority, err := parseTaskPriority(parts[2])
	return parts[1] + "a task" + parts[3] + trimmed[len(parts[0]):], priority, err
}

func parseReassignment(text string, mentionCount int) (Action, string) {
	text = strings.ToLower(strings.Join(strings.Fields(text), " "))
	parts := reassignment.FindStringSubmatch(strings.Trim(text, " .!?"))
	if parts == nil {
		return Action{}, ""
	}
	verb, details := parts[1], parts[3]
	var previous string
	target, hasTarget := strings.CutPrefix(details, "to ")
	if !hasTarget {
		previous, target, hasTarget = strings.Cut(details, " to ")
		if hasTarget && previous != "everyone" && !strings.HasPrefix(previous, "from ") {
			return Action{}, ""
		}
	}
	id, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		return Action{}, "Which task number should I update?"
	}
	if target == "everyone" || target == "the whole group" {
		return Action{Kind: Reassign, TaskID: id}, ""
	}
	if target == "me" {
		return Action{Kind: Reassign, TaskID: id, AssignToSender: true}, ""
	}
	if recipients, valid := taggedRecipients(target, mentionCount); valid {
		return Action{Kind: Reassign, TaskID: id, Recipients: recipients}, ""
	}
	if verb == "reassign" || verb == "assign" || hasTarget && (target == "ceo" || target == "the ceo" ||
		strings.HasPrefix(details, "everyone to ") || strings.HasPrefix(details, "from everyone to ") || strings.HasPrefix(target, "[member ")) {
		return Action{}, ReassignPrompt
	}
	return Action{}, ""
}

func taggedRecipients(text string, count int) ([]int, bool) {
	var recipients []int
	for {
		member := memberTarget.FindStringSubmatch(text)
		if member == nil {
			return nil, false
		}
		index, err := strconv.Atoi(member[1])
		if err != nil || index > count {
			return nil, false
		}
		recipients = append(recipients, index-1)
		text = text[len(member[0]):]
		if text == "" {
			return recipients, true
		}
		separator := memberSeparator.FindString(text)
		if separator == "" {
			return nil, false
		}
		text = text[len(separator):]
	}
}

func ExplicitTaskID(text string) (int64, bool) {
	matches := taskIDs.FindAllStringSubmatch(text, 2)
	if len(matches) != 1 {
		return 0, false
	}
	id, err := strconv.ParseInt(matches[0][1], 10, 64)
	return id, err == nil
}

const completionTaskList = `(?:the )?(?:tasks? )?#[1-9][0-9]*(?:(?: *, *(?:and )?| (?:and )?)#[1-9][0-9]*)*`

var completionRequest = regexp.MustCompile(`(?i)^(?:(?:can|could|would) you )?(?:please )?(?:mark ` + completionTaskList +
	` (?:as )?(?:done|completed?)|(?:complete|finish|done) ` + completionTaskList + `)(?: please)?$`)

func parseCompletionRequest(text string) (Action, string) {
	text = strings.Join(strings.Fields(strings.TrimRight(strings.TrimSpace(text), ".!?")), " ")
	if !completionRequest.MatchString(text) {
		return Action{}, ""
	}
	var ids []int64
	seen := make(map[int64]bool)
	for _, match := range taskIDs.FindAllStringSubmatch(text, -1) {
		id, err := strconv.ParseInt(match[1], 10, 64)
		if err != nil {
			return Action{}, fmt.Sprintf("Task number #%s is too large.", match[1])
		}
		if !seen[id] {
			ids = append(ids, id)
			seen[id] = true
		}
	}
	if len(ids) == 1 {
		return Action{Kind: Complete, TaskID: ids[0]}, ""
	}
	return Action{Kind: Complete, TaskIDs: ids}, ""
}

func (r ReplyContext) TaskIDForReply(text string) (int64, bool) {
	if taskIDs.MatchString(text) {
		return ExplicitTaskID(text)
	}
	if r.TaskID > 0 {
		return r.TaskID, true
	}
	var id int64
	for _, turn := range r.Chain {
		if turn.TaskID > 0 {
			if id != 0 && id != turn.TaskID {
				return 0, false
			}
			id = turn.TaskID
		}
	}
	return id, id > 0
}

func parseCommand(text string) (Action, error) {
	command, rest, _ := strings.Cut(strings.TrimSpace(text), " ")
	rest = strings.TrimSpace(rest)
	first, second, separated := strings.Cut(rest, "|")
	first, second = strings.TrimSpace(first), strings.TrimSpace(second)
	command = strings.ToLower(command)
	switch command {
	case "add":
		a := Action{Kind: Create, Title: first}
		if !separated {
			return a, nil
		}
		when, level, hasTime := strings.Cut(second, "|")
		if !hasTime {
			level = second
		}
		if parts := priorityCode.FindStringSubmatch(strings.TrimSpace(level)); parts != nil {
			priority, err := parseTaskPriority(parts[1])
			if err != nil {
				return Action{}, err
			}
			a.Priority = priority
			if !hasTime {
				return a, nil
			}
			second = strings.TrimSpace(when)
		}
		a.Kind, a.RemindAt = CreateReminder, second
		return a, nil
	case "once":
		if separated {
			return Action{Kind: OneTimeReminder, Title: second, RemindAt: first}, nil
		}
	case "reminders":
		if rest == "" {
			return Action{Kind: RemindersList}, nil
		}
	case "annual":
		if separated {
			parts := strings.Fields(first)
			if len(parts) == 1 {
				return Action{Kind: AnnualReminder, Title: second, MonthDay: parts[0]}, nil
			}
			if len(parts) == 2 {
				return Action{Kind: AnnualReminder, Title: second, MonthDay: parts[0], TimeOfDay: parts[1]}, nil
			}
		}
	case "memory":
		return Action{Kind: Memory, Query: rest}, nil
	case "cancel-reminder":
		id, err := strconv.ParseInt(strings.TrimPrefix(rest, "#"), 10, 64)
		if err == nil && id > 0 {
			return Action{Kind: CancelReminder, TaskID: id}, nil
		}
	case "list":
		if rest == "" {
			return Action{Kind: List}, nil
		}
	case "done", "remind":
		id, err := strconv.ParseInt(strings.TrimPrefix(first, "#"), 10, 64)
		if err == nil && id > 0 {
			if command == "done" && !separated {
				return Action{Kind: Complete, TaskID: id}, nil
			}
			if command == "remind" && separated {
				return Action{Kind: Reschedule, TaskID: id, RemindAt: second}, nil
			}
		}
	}
	return Action{}, ErrUnclear
}

func (a Action) validate(now time.Time, local *time.Location) (Action, int64, error) {
	a.Title = strings.Join(strings.Fields(a.Title), " ")
	if len(a.TaskIDs) > 0 {
		if a.Kind != Complete || a.TaskID != 0 {
			return a, 0, ErrUnclear
		}
		for _, id := range a.TaskIDs {
			if id <= 0 {
				return a, 0, ErrUnclear
			}
		}
	}
	if a.AssignToSender && a.Kind != CreateReminder && a.Kind != Reassign {
		return a, 0, ErrUnclear
	}
	if len(a.Titles) > 0 {
		if !a.AssignToSender || a.Title != "" || len(a.Titles) < 2 {
			return a, 0, ErrUnclear
		}
		for _, title := range a.Titles {
			if title == "" || len(title) > 240 {
				return a, 0, ErrUnclear
			}
		}
	}
	switch a.Kind {
	case Create, CreateReminder, AnnualReminder, OneTimeReminder:
		if a.Title == "" && len(a.Titles) == 0 {
			return a, 0, errors.New("What should I put down for that?")
		}
		if len(a.Title) > 240 || a.TaskID != 0 {
			return a, 0, ErrUnclear
		}
	case Reschedule, Reassign, ChangePriority, Complete, CancelReminder:
		if (a.TaskID <= 0 && len(a.TaskIDs) == 0) || a.Title != "" {
			return a, 0, ErrUnclear
		}
		if a.Kind == ChangePriority && !validTaskPriority(a.Priority) {
			return a, 0, ErrUnclear
		}
	case List, Memory, RemindersList:
		if a.TaskID != 0 || a.Title != "" {
			return a, 0, ErrUnclear
		}
	default:
		return a, 0, ErrUnclear
	}
	a.Query = strings.TrimSpace(a.Query)
	if len(a.Query) > 160 || a.Kind != Memory && a.Query != "" {
		return a, 0, ErrUnclear
	}
	if a.Kind == AnnualReminder {
		if a.RemindAt != "" || a.MissingSchedule != "" {
			return a, 0, ErrUnclear
		}
		if a.TimeOfDay == "" {
			a.TimeOfDay = "09:00"
		}
		next, err := NextAnnual(now, local, a.MonthDay, a.TimeOfDay)
		if err != nil {
			return a, 0, fmt.Errorf("Use an annual date of MM-DD and an optional 24-hour time of HH:MM.")
		}
		return a, next.Unix(), nil
	}
	if a.MonthDay != "" || a.TimeOfDay != "" {
		return a, 0, ErrUnclear
	}
	if a.Kind != CreateReminder && a.Kind != OneTimeReminder && a.Kind != Reschedule {
		if a.RemindAt != "" || a.MissingSchedule != "" {
			return a, 0, ErrUnclear
		}
		return a, 0, nil
	}
	if a.MissingSchedule != "" {
		if a.RemindAt != "" {
			return a, 0, ErrUnclear
		}
		return a, 0, missingScheduleQuestion(a.MissingSchedule)
	}
	date, err := parseTime(a.RemindAt, local)
	if err != nil {
		return a, 0, scheduleQuestion("What day and time should I remind you?")
	}
	if !date.After(now) {
		return a, 0, scheduleQuestion("That time has already passed. When should I remind you?")
	}
	return a, date.Unix(), nil
}

type scheduleQuestion string

func (q scheduleQuestion) Error() string { return string(q) }

func missingScheduleQuestion(missing string) error {
	switch missing {
	case "day":
		return scheduleQuestion("What day should I remind you?")
	case "time":
		return scheduleQuestion("What time should I remind you?")
	case "am_pm":
		return scheduleQuestion("Is that AM or PM?")
	case "day_and_am_pm":
		return scheduleQuestion("What day is that, and did you mean AM or PM?")
	case "day_and_time":
		return scheduleQuestion("What day and time should I remind you?")
	default:
		return ErrUnclear
	}
}

func parseTime(value string, local *time.Location) (time.Time, error) {
	if absolute, err := time.Parse(time.RFC3339, value); err == nil {
		return absolute, nil
	}
	const format = "2006-01-02 15:04"
	date, err := time.ParseInLocation(format, value, local)
	if err != nil || date.Format(format) != value {
		return time.Time{}, ErrUnclear
	}
	_, offset := date.Zone()
	for _, nearby := range []time.Time{date.Add(-24 * time.Hour), date.Add(24 * time.Hour)} {
		_, nearbyOffset := nearby.Zone()
		if nearbyOffset != offset && date.Add(time.Duration(offset-nearbyOffset)*time.Second).Format(format) == value {
			return time.Time{}, ErrUnclear
		}
	}
	return date, nil
}

func NextAnnual(now time.Time, loc *time.Location, monthDay, clock string) (time.Time, error) {
	day, err := time.Parse("01-02", monthDay)
	if err != nil || day.Format("01-02") != monthDay {
		return time.Time{}, ErrUnclear
	}
	at, err := time.Parse("15:04", clock)
	if err != nil || at.Format("15:04") != clock {
		return time.Time{}, ErrUnclear
	}
	year := now.In(loc).Year()
	for y := year; y <= year+8; y++ {
		date := time.Date(y, day.Month(), day.Day(), at.Hour(), at.Minute(), 0, 0, loc)
		if date.Month() == day.Month() && date.Day() == day.Day() && date.After(now) &&
			date.Hour() == at.Hour() && date.Minute() == at.Minute() {
			return date, nil
		}
	}
	return time.Time{}, ErrUnclear
}
