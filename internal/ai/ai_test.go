package ai

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"ziqx/whatsapp-assistant/internal/group"
	"ziqx/whatsapp-assistant/internal/sqlite"
)

func TestJevRoutesQuestionToStructuredTextProvider(t *testing.T) {
	const jevPrompt = "Classify this as a question about payroll benefits."
	const textPrompt = "Give a short and direct answer."
	db, err := sqlite.Open(t.Context(), filepath.Join(t.TempDir(), "prompts.db"), PromptSchema)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	prompts := &PromptStore{DB: db}
	for name, instructions := range map[string]string{"jev.intent": jevPrompt, "text.group_answer": textPrompt} {
		if err := prompts.Set(t.Context(), name, instructions); err != nil {
			t.Fatal(err)
		}
	}
	jev := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer jev-test" || r.URL.Path != "/v1/systemone" {
			t.Errorf("unexpected Jev request: %s", r.URL.Path)
		}
		var req struct {
			State     map[string]string         `json:"state"`
			Questions map[string]choiceQuestion `json:"questions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.State["message"] != "What does EPF stand for?" ||
			req.Questions["intent"].Criteria[group.Ask] == "" || req.Questions["intent"].Instructions != jevPrompt {
			t.Errorf("unexpected Jev request data: %+v %v", req, err)
		}
		fmt.Fprint(w, `{"answers":{"intent":{"type":"choice","choice":"ask","confidence":0.95,"probabilities":{"ask":0.98}}}}`)
	}))
	defer jev.Close()
	text := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages       []chatMessage  `json:"messages"`
			ResponseFormat map[string]any `json:"response_format"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.ResponseFormat["type"] != "json_schema" ||
			len(req.Messages) != 2 || req.Messages[0].Content != textPrompt ||
			!strings.Contains(req.Messages[1].Content, "previous turn") || !strings.Contains(req.Messages[1].Content, `"sender_preferred_name":"Boss"`) {
			t.Errorf("unexpected text request: %+v %v", req, err)
		}
		fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"content":"{\"answer\":\"EPF stands for Employees' Provident Fund.\"}"}}]}`)
	}))
	defer text.Close()
	c := Client{HTTP: text.Client(), JevURL: jev.URL + "/v1/systemone", JevKey: "jev-test", JevModel: "jev-latest",
		TextURL: text.URL + "/v1/chat/completions", TextModel: "mock", JSONMode: "json_schema", Prompts: prompts}
	answer, err := c.Interpret(t.Context(), "What does EPF stand for?", group.ReplyContext{SenderName: "Boss"}, time.Now(), "UTC", []string{"previous turn"}, 0)
	if err != nil || answer.Kind != group.Ask || !strings.Contains(answer.Reply, "Provident Fund") {
		t.Fatalf("unexpected reply: %+v %v", answer, err)
	}
}

func TestQuotedBotMessageReachesIntentAndTextProviders(t *testing.T) {
	now := time.Date(2026, 11, 30, 11, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, message string
		quote         group.ReplyContext
		intent        group.Kind
		textResult    string
	}{
		{"answer follow-up", "What does that part mean?", group.ReplyContext{BotMessage: "EPF is a retirement savings scheme."},
			group.Ask, `{"answer":"It means a portion of your pay is saved for retirement."}`},
		{"linked task", "Move this to tomorrow at 9 AM", group.ReplyContext{BotMessage: "Can you send the invoice? (task #4)", TaskID: 4},
			group.Reschedule, `{"remind_at":"2026-12-01 09:00"}`},
		{"answers clarification", "9 AM", group.ReplyContext{BotMessage: "What time should I remind you?", EarlierRequest: "Remind us about the invoice tomorrow", EarlierRequestAt: now.Unix()},
			group.OneTimeReminder, `{"title":"Invoice","remind_at":"2026-12-01 09:00"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertContext := func(state map[string]any) {
				if state["message"] != tc.message || state["quoted_bot_message"] != tc.quote.BotMessage ||
					tc.quote.EarlierRequest != "" && (state["earlier_request"] != tc.quote.EarlierRequest || state["earlier_request_local_time"] != now.Format(time.RFC3339)) {
					t.Errorf("unexpected context: %+v", state)
				}
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/jev":
					var req struct{ State map[string]any }
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
					}
					assertContext(req.State)
					fmt.Fprintf(w, `{"answers":{"intent":{"type":"choice","choice":%q,"confidence":1,"probabilities":{%q:1}}}}`, tc.intent, tc.intent)
				case "/text":
					var req struct{ Messages []chatMessage }
					var state map[string]any
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 || json.Unmarshal([]byte(req.Messages[1].Content), &state) != nil {
						t.Errorf("unexpected text request: %+v (%v)", req, err)
					}
					assertContext(state)
					fmt.Fprintf(w, `{"choices":[{"finish_reason":"stop","message":{"content":%q}}]}`, tc.textResult)
				}
			}))
			defer server.Close()
			c := Client{HTTP: server.Client(), JevURL: server.URL + "/jev", TextURL: server.URL + "/text", JSONMode: "json_schema"}
			got, err := c.Interpret(t.Context(), tc.message, tc.quote, now, "UTC", nil, 0)
			if err != nil || got.Kind != tc.intent || got.TaskID != tc.quote.TaskID ||
				tc.intent == group.Ask && got.Reply == "" || tc.intent != group.Ask && got.RemindAt != "2026-12-01 09:00" {
				t.Fatalf("unexpected action: %+v (%v)", got, err)
			}
		})
	}
}

func TestScheduleResolutionUsesTheEarlierDateAndNewTime(t *testing.T) {
	zone := time.FixedZone("IST", 19800)
	requested := time.Date(2026, 11, 29, 21, 58, 0, 0, zone)
	const earlier = "Contact Aimer for sales internship tomorrow. Assign to [member 1]"
	const question = "What time should I remind you?"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Messages []chatMessage }
		var input map[string]string
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 || json.Unmarshal([]byte(req.Messages[1].Content), &input) != nil ||
			input["message"] != "11am" || input["quoted_bot_message"] != question || input["earlier_request"] != earlier ||
			input["earlier_request_local_time"] != requested.Format(time.RFC3339) || input["schedule_follow_up"] != "true" || input["intent"] != "create_reminder" {
			t.Errorf("unexpected schedule extraction input: %+v (%v)", input, err)
		}
		fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"content":"{\"remind_at\":\"2026-11-30 11:00\"}"}}]}`)
	}))
	defer server.Close()
	c := Client{HTTP: server.Client(), TextURL: server.URL, JSONMode: "json_schema"}
	got, err := c.ResolveSchedule(t.Context(), group.CreateReminder, "11am", group.ReplyContext{
		BotMessage: question, EarlierRequest: earlier, EarlierRequestAt: requested.Unix(),
	}, requested.Add(time.Minute), "Asia/Kolkata")
	if err != nil || got.RemindAt != "2026-11-30 11:00" || got.MissingSchedule != "" {
		t.Fatalf("unexpected resolution: %+v (%v)", got, err)
	}
}

func TestClockOnlyReminderUsesLocalSendTimeAndQuotedAncestors(t *testing.T) {
	zone := time.FixedZone("IST", 19800)
	sent := time.Date(2026, 12, 2, 6, 49, 0, 0, zone)
	const task = "Deploy the Coolteam website"
	const followUp = "After the final review"
	const message = "Remind me at 8:30"
	turns := []group.ReplyTurn{
		{Text: followUp, Assistant: true}, {Text: "When is it ready?"},
		{Text: "The build passed"}, {Text: task, SentAt: sent.Add(-time.Minute).Unix()},
	}
	wantChain := fmt.Sprintf("Assistant: %q\nMember: %q\nMember: %q\nMember %s: %q\n",
		followUp, turns[1].Text, turns[2].Text, sent.Add(-time.Minute).Format(time.RFC3339), task)
	assertState := func(input map[string]string) {
		t.Helper()
		chain := input["reply_chain_newest_first"]
		if input["message"] != message || input["local_time"] != sent.Format(time.RFC3339) || input["timezone"] != "Asia/Kolkata" ||
			chain != wantChain {
			t.Errorf("unexpected AI context: %+v", input)
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/jev":
			var req choiceRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			assertState(req.State)
			if req.Questions["task_name"].Criteria["turn_4"] == "" || r.Header.Get("TypeSafe-Danger-Zone-Long-Context") != "true" {
				t.Error("missing thread title option or long-context header")
			}
			fmt.Fprint(w, `{"answers":{"intent":{"type":"choice","choice":"self_reminder","confidence":1,"probabilities":{"self_reminder":1}},"task_name":{"type":"choice","choice":"turn_4","probabilities":{"turn_4":1}}}}`)
		case "/text":
			var req struct{ Messages []chatMessage }
			var input map[string]string
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 || json.Unmarshal([]byte(req.Messages[1].Content), &input) != nil {
				t.Errorf("unexpected extraction request: %+v (%v)", req, err)
			}
			assertState(input)
			fields := `{"title":"Deploy","remind_at":"8:30"}`
			fmt.Fprintf(w, `{"choices":[{"finish_reason":"stop","message":{"content":%q}}]}`, fields)
		}
	}))
	defer server.Close()
	c := Client{HTTP: server.Client(), JevURL: server.URL + "/jev", TextURL: server.URL + "/text", JSONMode: "json_schema"}
	got, err := c.Interpret(t.Context(), message, group.ReplyContext{
		BotMessage: followUp, Chain: turns,
	}, sent, "Asia/Kolkata", nil, 0)
	if err != nil || got.Kind != group.CreateReminder || !got.AssignToSender || got.Title != task || got.RemindAt != "2026-12-02 08:30" || got.MissingSchedule != "" {
		t.Fatalf("unexpected reminder: %+v (%v)", got, err)
	}
}

func TestResolveReminderTime(t *testing.T) {
	morning := time.Date(2026, 12, 2, 6, 49, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, value, missing, message string
		now                           time.Time
		wantTime, wantMissing         string
	}{
		{"bare morning", "8:30", "", "", morning, "2026-12-02 08:30", ""},
		{"bare evening", "8:30", "", "", morning.Add(3 * time.Hour), "2026-12-02 20:30", ""},
		{"past explicit AM", "8:30 AM", "", "", morning.Add(3 * time.Hour), "2026-12-02 08:30", ""},
		{"explicit PM", "12:30 PM", "", "", morning, "2026-12-02 12:30", ""},
		{"24 hour", "15:40", "", "", morning, "2026-12-02 15:40", ""},
		{"legacy day prompt", "", "day", "remind me to deploy coolteam website @ 9am", morning, "2026-12-02 09:00", ""},
		{"explicit date and ambiguous time", "", "am_pm", "meeting tomorrow at 8:30", morning, "", "am_pm"},
		{"explicit date and time", "2026-12-03 09:00", "", "", morning, "2026-12-03 09:00", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotTime, gotMissing := resolveReminderTime(tc.value, tc.missing, tc.message, tc.now)
			if gotTime != tc.wantTime || gotMissing != tc.wantMissing {
				t.Fatalf("got %q and %q, want %q and %q", gotTime, gotMissing, tc.wantTime, tc.wantMissing)
			}
		})
	}
}

func TestSchedulingTagsAssigneeAndKeepsContextMemberOutOfDelivery(t *testing.T) {
	const message = "[member 1], please call [member 2] tomorrow at 4 PM"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/jev":
			var req struct {
				Questions map[string]choiceQuestion `json:"questions"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil ||
				!strings.Contains(req.Questions["member_1"].Instructions, "[member 1]") ||
				!strings.Contains(req.Questions["member_2"].Instructions, "[member 2]") ||
				len(req.Questions["priority"].Criteria) != 5 {
				t.Errorf("missing individualized member questions: %v", err)
			}
			fmt.Fprint(w, `{"answers":{
				"intent":{"type":"choice","choice":"one_time_reminder","confidence":1,"probabilities":{"one_time_reminder":1}},
				"record":{"type":"choice","choice":"reminder","probabilities":{"reminder":0.6}},
				"priority":{"type":"choice","choice":"3","probabilities":{"3":0.85}},
				"member_1":{"type":"choice","choice":"assignee","probabilities":{"assignee":0.96,"recipient":0.02}},
				"member_2":{"type":"choice","choice":"context","probabilities":{"context":1}}
			}}`)
		case "/text":
			content, _ := json.Marshal(map[string]string{
				"title": "Call a group member", "remind_at": "2026-11-28 16:00",
				"query": "unrelated extraction",
			})
			fmt.Fprintf(w, `{"choices":[{"finish_reason":"stop","message":{"content":%q}}]}`, content)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := Client{HTTP: server.Client(), JevURL: server.URL + "/jev", TextURL: server.URL + "/text", JSONMode: "json_schema"}
	action, err := client.Interpret(t.Context(), message, group.ReplyContext{}, time.Now(), "UTC", nil, 2)
	if err != nil || action.Kind != group.CreateReminder || !slices.Equal(action.Recipients, []int{0}) ||
		action.Query != "" || action.RemindAt != "2026-11-28 16:00" || action.Priority != 3 {
		t.Fatalf("unexpected action: %+v %v", action, err)
	}
}

func TestClassifyTaskPriorityForCommandTitle(t *testing.T) {
	const title = "Restore the production checkout outage"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req choiceRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.State["message"] != title ||
			len(req.Questions) != 1 || len(req.Questions["priority"].Criteria) != 5 {
			t.Errorf("unexpected priority request: %+v (%v)", req, err)
		}
		fmt.Fprint(w, `{"answers":{"priority":{"type":"choice","choice":"1","probabilities":{"1":0.98}}}}`)
	}))
	defer server.Close()
	c := Client{HTTP: server.Client(), JevURL: server.URL}
	if priority, err := c.ClassifyTaskPriority(t.Context(), title, group.ReplyContext{}, time.Now()); err != nil || priority != 1 {
		t.Fatalf("classified as P%d (%v)", priority, err)
	}
}

func TestUncertainIntentUsesReplyOnly(t *testing.T) {
	for _, tc := range []struct {
		text, intent, answer string
		confidence           float64
	}{
		{"Go learn and come back later", "create", "Haha, fair 😄", 0.31},
		{"Which means anyone can fill it. Good job", "chat", "Thanks 😄", 0.41},
		{"Remember Ziqxy can remember things too", "other", "", 0.90},
	} {
		t.Run(tc.text, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/jev" {
					fmt.Fprintf(w, `{"answers":{"intent":{"type":"choice","choice":%q,"confidence":%f,"probabilities":{%q:0.92}}}}`, tc.intent, tc.confidence, tc.intent)
					return
				}
				var req struct {
					Messages       []chatMessage  `json:"messages"`
					ResponseFormat map[string]any `json:"response_format"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 ||
					!strings.Contains(req.Messages[1].Content, `"uncertain_intent":true`) ||
					!strings.Contains(req.Messages[1].Content, "same group context") ||
					!strings.Contains(req.Messages[0].Content, "Never claim that you took a task") {
					t.Errorf("unexpected reply-only request: %+v (%v)", req, err)
				}
				content, _ := json.Marshal(map[string]string{"answer": tc.answer})
				fmt.Fprintf(w, `{"choices":[{"finish_reason":"stop","message":{"content":%q}}]}`, content)
			}))
			defer server.Close()
			c := Client{HTTP: server.Client(), JevURL: server.URL + "/jev", TextURL: server.URL + "/text", JSONMode: "json_schema"}
			got, err := c.Interpret(t.Context(), tc.text, group.ReplyContext{}, time.Now(), "UTC", []string{"same group context"}, 0)
			if err != nil || got.Kind != group.Chat || got.TaskID != 0 || got.Reply != tc.answer {
				t.Fatalf("unexpected reply: %+v (%v)", got, err)
			}
		})
	}
}

func TestJevSelfReminderBecomesTrackedTask(t *testing.T) {
	const (
		direct = "remind me to send the invoice tomorrow at 9am"
		refers = "remind me to do this tomorrow at 9am"
		quote  = "Could someone send the invoice?"
	)
	now := time.Date(2026, 11, 29, 18, 0, 0, 0, time.FixedZone("IST", 19800))
	for _, tc := range []struct {
		name, message, quoted, intent string
		wantClarification             bool
	}{
		{"named task", direct, "", "self_reminder", false},
		{"same-chat quote", refers, quote, "self_reminder", false},
		{"ordinary reminder route", direct, "", "one_time_reminder", false},
		{"missing task", refers, "", "self_reminder", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/jev" {
					var req struct {
						State     map[string]string         `json:"state"`
						Questions map[string]choiceQuestion `json:"questions"`
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.State["message"] != tc.message ||
						req.Questions["intent"].Criteria[selfReminder] == "" || req.State["quoted_task"] != tc.quoted {
						t.Errorf("unexpected Jev request: %+v, %v", req, err)
					}
					fmt.Fprintf(w, `{"answers":{"intent":{"type":"choice","choice":%q,"confidence":0.95,"probabilities":{%q:0.98}}}}`, tc.intent, tc.intent)
					return
				}
				if tc.wantClarification {
					t.Error("asked the text provider to invent an unspecified task")
				}
				var req struct {
					Messages []chatMessage `json:"messages"`
				}
				var inputs map[string]string
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 ||
					json.Unmarshal([]byte(req.Messages[1].Content), &inputs) != nil || inputs["intent"] != "create_reminder" ||
					inputs["quoted_task"] != tc.quoted || inputs["message"] != tc.message || inputs["timezone"] != "Asia/Kolkata" {
					t.Errorf("unexpected task extraction input: %+v (%v)", inputs, err)
				}
				fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"content":"{\"title\":\"Send the invoice\",\"remind_at\":\"2026-11-30 09:00\"}"}}]}`)
			}))
			defer server.Close()
			c := Client{HTTP: server.Client(), JevURL: server.URL + "/jev", TextURL: server.URL + "/text", JSONMode: "json_schema"}
			got, err := c.Interpret(t.Context(), tc.message, group.ReplyContext{QuotedTask: tc.quoted}, now, "Asia/Kolkata", nil, 0)
			if tc.wantClarification {
				if err != nil || got.Kind != group.Chat || got.AssignToSender || got.Reply != clarifySelfTask {
					t.Fatalf("missing task did not ask for clarification: %+v (%v)", got, err)
				}
			} else if err != nil || got.Kind != group.CreateReminder || !got.AssignToSender ||
				got.Title != "Send the invoice" || got.RemindAt != "2026-11-30 09:00" {
				t.Fatalf("did not make a self-assigned task: %+v (%v)", got, err)
			}
		})
	}
}

func TestExplicitTaggedAssignmentUsesJevPriorityEvenWhenIntentIsUncertain(t *testing.T) {
	const title = "Attend website competition as judge at DBI"
	const work = "attend website competition as judge at dbi at 10:00 am today"
	const remindAt = "2026-12-01 10:00"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/jev" {
			var req choiceRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Questions["priority"].Type != "choice" {
				t.Errorf("Jev was not asked to choose a priority: %+v (%v)", req, err)
			}
			fmt.Fprint(w, `{"answers":{"intent":{"type":"choice","choice":"other","confidence":0.40,"probabilities":{"other":0.59}},"priority":{"type":"choice","choice":"2"}}}`)
			return
		}
		var req struct{ Messages []chatMessage }
		var input map[string]string
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 ||
			json.Unmarshal([]byte(req.Messages[1].Content), &input) != nil || input["intent"] != "create_reminder" ||
			input["message"] != work || input["direct_assignment"] != "true" {
			t.Errorf("expected task extraction, got %+v (%v)", input, err)
		}
		content, _ := json.Marshal(fields{Title: title, RemindAt: remindAt})
		fmt.Fprintf(w, `{"choices":[{"finish_reason":"stop","message":{"content":%q}}]}`, content)
	}))
	defer server.Close()
	c := Client{HTTP: server.Client(), JevURL: server.URL + "/jev", TextURL: server.URL + "/text", JSONMode: "json_schema"}
	now := time.Date(2026, 12, 1, 9, 28, 0, 0, time.FixedZone("IST", 19800))
	action, err := c.Interpret(t.Context(), "assign [member 1] to "+work, group.ReplyContext{}, now, "Asia/Kolkata", nil, 1)
	if err != nil || action.Kind != group.CreateReminder || action.Title != title || action.RemindAt != remindAt ||
		action.Priority != 2 || !slices.Equal(action.Recipients, []int{0}) || action.Reply != "" {
		t.Fatalf("did not create an assigned task with Jev priority: %+v (%v)", action, err)
	}
}

func TestExplicitSelfAssignmentKeepsSenderWhenJevSelectsReminder(t *testing.T) {
	const message = "assign to me to deploy wusooly api at 12pm"
	const title = "deploy wusooly api"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/jev" {
			var req choiceRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.State["message"] != message || req.Questions["priority"].Type != "choice" {
				t.Errorf("unexpected Jev request: %+v (%v)", req, err)
			}
			fmt.Fprint(w, `{"answers":{"intent":{"type":"choice","choice":"one_time_reminder","confidence":1,"probabilities":{"one_time_reminder":1}},"record":{"type":"choice","choice":"task","probabilities":{"task":1}},"priority":{"type":"choice","choice":"3"}}}`)
			return
		}
		var req struct{ Messages []chatMessage }
		var input map[string]string
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 ||
			json.Unmarshal([]byte(req.Messages[1].Content), &input) != nil || input["intent"] != "create_reminder" ||
			input["message"] != title+" at 12pm" || input["direct_assignment"] != "true" {
			t.Errorf("unexpected task extraction request: %+v (%v)", input, err)
		}
		content := `{"title":"deploy wusooly api","remind_at":"12:00 PM"}`
		fmt.Fprintf(w, `{"choices":[{"finish_reason":"stop","message":{"content":%q}}]}`, content)
	}))
	defer server.Close()
	client := Client{HTTP: server.Client(), JevURL: server.URL + "/jev", TextURL: server.URL + "/text", JSONMode: "json_schema"}
	sent := time.Date(2026, 12, 2, 11, 4, 0, 0, time.FixedZone("IST", 19800))
	action, err := client.Interpret(t.Context(), message, group.ReplyContext{}, sent, "Asia/Kolkata", nil, 0)
	if err != nil || action.Kind != group.CreateReminder || !action.AssignToSender || len(action.Recipients) != 0 ||
		action.Title != title || action.RemindAt != "2026-12-02 12:00" || action.Priority != 3 {
		t.Fatalf("unexpected self-assigned task: %+v (%v)", action, err)
	}
}

func TestJevTaskOwnerAndReplyContext(t *testing.T) {
	const request = "Assign this to [member 1]"
	for _, tc := range []struct {
		name, message, intent string
		reply                 group.ReplyContext
		mentions              int
	}{
		{"self assignment", "Assign me Logos needed for: workforce, tasks, developers and invoice by tomorrow 5:00 PM", "one_time_reminder", group.ReplyContext{}, 0},
		{"quoted confirmation", request, "reassign", group.ReplyContext{TaskID: 19}, 1},
		{"task earlier in thread", request, "reassign", group.ReplyContext{Chain: []group.ReplyTurn{{Text: "This one"}, {Text: "Logo task", Assistant: true, TaskID: 19}}}, 1},
		{"number clarification", "19", "other", group.ReplyContext{TaskID: 19, BotMessage: group.ReassignNumberPrompt, EarlierRequest: request}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/text" {
					fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"content":"{\"title\":\"Design logos\",\"remind_at\":\"2026-12-05 17:00\"}"}}]}`)
					return
				}
				var req choiceRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.State["message"] != tc.message || req.Questions["owner"].Type != "choice" {
					t.Errorf("unexpected Jev input: %+v (%v)", req, err)
					return
				}
				if tc.mentions > 0 && ((req.State["quoted_task_id"] != "19" && req.State["thread_task_id"] != "19") || req.Questions["member_1"].Type != "choice") {
					t.Errorf("missing task or member context: %+v", req)
				}
				owner := "other"
				if tc.mentions == 0 {
					owner = "sender"
				}
				fmt.Fprintf(w, `{"answers":{"intent":{"type":"choice","choice":%q,"confidence":1,"probabilities":{%q:1}},"owner":{"type":"choice","choice":%q,"probabilities":{%q:1}},"member_1":{"type":"choice","choice":"assignee","probabilities":{"assignee":1}}}}`, tc.intent, tc.intent, owner, owner)
			}))
			defer server.Close()
			client := Client{HTTP: server.Client(), JevURL: server.URL + "/jev", TextURL: server.URL + "/text"}
			now := time.Date(2026, 12, 4, 15, 14, 0, 0, time.UTC)
			action, err := client.Interpret(t.Context(), tc.message, tc.reply, now, "UTC", nil, tc.mentions)
			if err != nil {
				t.Fatal(err)
			}
			if tc.mentions == 0 {
				if action.Kind != group.CreateReminder || !action.AssignToSender || action.RemindAt != "2026-12-05 17:00" {
					t.Fatalf("unexpected self-assignment: %+v", action)
				}
			} else if action.Kind != group.Reassign || action.TaskID != 19 || !slices.Equal(action.Recipients, []int{0}) {
				t.Fatalf("unexpected reassignment: %+v", action)
			}
		})
	}
}
