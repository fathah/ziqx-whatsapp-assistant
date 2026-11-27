package ai

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"ziqx/whatsapp-assistant/internal/group"
)

func TestJevRoutesQuestionToStructuredTextProvider(t *testing.T) {
	jev := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer jev-test" || r.URL.Path != "/v1/systemone" {
			t.Errorf("unexpected Jev request: %s", r.URL.Path)
		}
		var req struct {
			State     map[string]string         `json:"state"`
			Questions map[string]choiceQuestion `json:"questions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.State["message"] != "What does EPF stand for?" ||
			req.Questions["intent"].Criteria[group.Ask] == "" {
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
			len(req.Messages) != 2 || !strings.Contains(req.Messages[1].Content, "previous turn") {
			t.Errorf("unexpected text request: %+v %v", req, err)
		}
		fmt.Fprint(w, `{"choices":[{"finish_reason":"stop","message":{"content":"{\"answer\":\"EPF stands for Employees' Provident Fund.\"}"}}]}`)
	}))
	defer text.Close()
	c := Client{HTTP: text.Client(), JevURL: jev.URL + "/v1/systemone", JevKey: "jev-test", JevModel: "jev-latest",
		TextURL: text.URL + "/v1/chat/completions", TextModel: "mock", JSONMode: "json_schema"}
	answer, err := c.Interpret(t.Context(), "What does EPF stand for?", time.Now(), "UTC", []string{"previous turn"}, 0)
	if err != nil || answer.Kind != group.Ask || !strings.Contains(answer.Reply, "Provident Fund") {
		t.Fatalf("unexpected reply: %+v %v", answer, err)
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
				!strings.Contains(req.Questions["member_2"].Instructions, "[member 2]") {
				t.Errorf("missing individualized member questions: %v", err)
			}
			fmt.Fprint(w, `{"answers":{
				"intent":{"type":"choice","choice":"one_time_reminder","confidence":1,"probabilities":{"one_time_reminder":1}},
				"record":{"type":"choice","choice":"reminder","probabilities":{"reminder":0.6}},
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
	action, err := client.Interpret(t.Context(), message, time.Now(), "UTC", nil, 2)
	if err != nil || action.Kind != group.CreateReminder || !slices.Equal(action.Recipients, []int{0}) ||
		action.Query != "" || action.RemindAt != "2026-11-28 16:00" {
		t.Fatalf("unexpected action: %+v %v", action, err)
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
			got, err := c.Interpret(t.Context(), tc.text, time.Now(), "UTC", []string{"same group context"}, 0)
			if err != nil || got.Kind != group.Chat || got.TaskID != 0 || got.Reply != tc.answer {
				t.Fatalf("unexpected reply: %+v (%v)", got, err)
			}
		})
	}
}
