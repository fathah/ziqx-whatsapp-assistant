package ai

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"ziqx/whatsapp-assistant/internal/group"
)

func TestJevExtractsClientFromCurrentMessage(t *testing.T) {
	for _, tc := range []struct {
		message string
		want    group.Client
	}{
		{"hey add abdullah as client and link to ABC LLP his number is 987654321",
			group.Client{Name: "abdullah", Company: "ABC LLP", WhatsApp: "987654321"}},
		{"Add client Alex Smith from Example Ltd, WhatsApp +1 202 555 0123, website example.com, project Mobile App",
			group.Client{Name: "Alex Smith", Company: "Example Ltd", WhatsApp: "+1 202 555 0123", Website: "example.com", Project: "Mobile App"}},
	} {
		t.Run(tc.want.Name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req choiceRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.State["message"] != tc.message {
					t.Errorf("invalid Jev request: %+v %v", req, err)
				}
				if intent, ok := req.Questions["intent"]; ok {
					if intent.Criteria[group.AddClient] == "" {
						t.Error("missing client intent")
					}
					w.Write([]byte(`{"answers":{"intent":{"type":"choice","choice":"add_client","probabilities":{"add_client":1},"confidence":1}}}`))
					return
				}
				if len(req.State) != 1 {
					t.Error("extra context reached client extraction")
				}
				expected := map[string]string{"client_name": tc.want.Name, "company_name": tc.want.Company,
					"whatsapp": tc.want.WhatsApp, "website": tc.want.Website, "project": tc.want.Project}
				answers := make(map[string]choiceAnswer)
				for field, q := range req.Questions {
					choice := group.Kind("none")
					if q.Type != "choice" || q.Criteria["none"] == "" {
						t.Errorf("missing choice or none for %s", field)
					}
					for key, value := range q.Criteria {
						if value == expected[field] {
							choice = key
						}
					}
					answers[field] = choiceAnswer{Type: "choice", Choice: choice, Probabilities: map[group.Kind]float64{choice: 1}}
				}
				json.NewEncoder(w).Encode(map[string]any{"answers": answers})
			}))
			defer server.Close()
			c := Client{HTTP: server.Client(), JevURL: server.URL}
			a, err := c.Interpret(t.Context(), tc.message, group.ReplyContext{SenderName: "Other"}, time.Now(), "UTC", nil, 0)
			if err != nil || a.Kind != group.AddClient {
				t.Fatalf("intent: %+v %v", a, err)
			}
			if got, err := c.ExtractClient(t.Context(), tc.message); err != nil || got != tc.want {
				t.Fatalf("client: %+v %v, want %+v", got, err, tc.want)
			}
		})
	}
}

func TestClientExtractionRejectsUnknownChoices(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"answers":{"client_name":{"type":"choice","choice":"invented","probabilities":{"invented":1}},"company_name":{"type":"choice","choice":"none","probabilities":{"none":1}},"project":{"type":"choice","choice":"none","probabilities":{"none":1}}}}`))
	}))
	defer server.Close()
	c := Client{HTTP: server.Client(), JevURL: server.URL}
	if _, err := c.ExtractClient(t.Context(), "add Ava as client"); !errors.Is(err, group.ErrUnclear) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestClientDraftWriterAndRouting(t *testing.T) {
	loc := time.FixedZone("IST", 19800)
	now := time.Date(2026, 12, 29, 15, 12, 0, 0, loc)
	for _, tc := range []struct {
		kind                group.Kind
		request, reply, due string
	}{
		{group.ContactClient, "Could you message Sam for an update?", "Hi Sam! Could you share a quick update when you have a minute?", ""},
		{group.RemindClient, "Please send Sam a payment reminder tomorrow at 9am", "Hi Sam! Just a gentle reminder about the payment. Thanks!", "2026-12-30 09:00"},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/jev" {
					var req choiceRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Questions["intent"].Criteria[tc.kind] == "" {
						t.Errorf("client intent missing: %v", err)
					}
					json.NewEncoder(w).Encode(map[string]any{"answers": map[string]choiceAnswer{"intent": {Type: "choice", Choice: tc.kind, Confidence: new(1.0), Probabilities: map[group.Kind]float64{tc.kind: 1}}}})
					return
				}
				var req struct {
					Messages       []chatMessage
					ResponseFormat struct {
						Schema struct{ Name string } `json:"json_schema"`
					} `json:"response_format"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 || req.ResponseFormat.Schema.Name != "client_message" || req.Messages[0].Content != clientMessageInstructions {
					t.Errorf("draft request: %+v, err: %v", req, err)
					return
				}
				var input map[string]any
				if err := json.Unmarshal([]byte(req.Messages[1].Content), &input); err != nil || len(input) != 4 || input["request"] != tc.request || input["local_time"] != now.Format(time.RFC3339) || input["timezone"] != "IST" || input["scheduled"] != (tc.kind == group.RemindClient) {
					t.Errorf("draft input: %+v, err: %v", input, err)
				}
				content, _ := json.Marshal(map[string]string{"recipient": "Sam", "message": tc.reply, "remind_at": tc.due})
				json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": string(content)}}}})
			}))
			defer server.Close()
			c := Client{HTTP: server.Client(), JevURL: server.URL + "/jev", TextURL: server.URL + "/text", JSONMode: "json_schema"}
			a, err := c.Interpret(t.Context(), tc.request, group.ReplyContext{}, now, "IST", nil, 0)
			if err != nil || a.Kind != tc.kind {
				t.Fatalf("routed to %v: %v", a, err)
			}
			got, err := c.DraftClientMessage(t.Context(), tc.request, now, tc.kind == group.RemindClient)
			if err != nil || got != (group.ClientMessage{Recipient: "Sam", Message: tc.reply, RemindAt: tc.due}) {
				t.Fatalf("draft: %+v %v", got, err)
			}
		})
	}
}

func TestClientReplyWriterOnlyDraftsText(t *testing.T) {
	input := group.ClientReplyRequest{ClientName: "Sam", PreviousMessage: "Could you send the link?", ClientReply: "Tonight?", Instruction: "say that works"}
	for _, extra := range []bool{false, true} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Messages       []chatMessage
				ResponseFormat struct {
					Schema struct {
						Name   string
						Schema struct {
							Properties map[string]any
						}
					} `json:"json_schema"`
				} `json:"response_format"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 || req.Messages[0].Content != clientReplyInstructions ||
				req.ResponseFormat.Schema.Name != "client_reply" || len(req.ResponseFormat.Schema.Schema.Properties) != 1 || req.ResponseFormat.Schema.Schema.Properties["message"] == nil {
				t.Errorf("unexpected reply request: %+v %v", req, err)
				return
			}
			want, _ := json.Marshal(input)
			if req.Messages[1].Content != string(want) {
				t.Errorf("unexpected context: %s", req.Messages[1].Content)
			}
			response := map[string]string{"message": "Tonight works, thanks!"}
			if extra {
				response["recipient"] = "Somebody Else"
			}
			content, _ := json.Marshal(response)
			json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"finish_reason": "stop", "message": map[string]string{"content": string(content)}}}})
		}))
		c := Client{HTTP: server.Client(), TextURL: server.URL, JSONMode: "json_schema"}
		got, err := c.DraftClientReply(t.Context(), input)
		server.Close()
		if extra && err == nil || !extra && (err != nil || got != "Tonight works, thanks!") {
			t.Fatalf("extra field %v: got %q %v", extra, got, err)
		}
	}
}
