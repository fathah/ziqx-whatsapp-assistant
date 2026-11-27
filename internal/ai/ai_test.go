package ai

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	answer, err := c.Interpret(t.Context(), "What does EPF stand for?", time.Now(), "UTC", []string{"previous turn"})
	if err != nil || answer.Kind != group.Ask || !strings.Contains(answer.Reply, "Provident Fund") {
		t.Fatalf("unexpected reply: %+v %v", answer, err)
	}
}
