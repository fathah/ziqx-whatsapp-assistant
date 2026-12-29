package admin

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"ziqx/whatsapp-assistant/internal/ai"
	"ziqx/whatsapp-assistant/internal/group"
)

type dashboardData struct {
	Title, State, CSRF, Message, WakeWord, Expiry string
	Paused, AuthEnabled, TestPollEnabled, Saved   bool
	Location                                      *time.Location
	Channels                                      []group.Channel
	Tasks                                         []group.Task
	Reminders                                     []group.Reminder
	MeetingReminders                              []group.MeetingReminder
	ClientReminders                               []group.ClientReminder
	People                                        []group.Person
	Clients                                       []group.Client
	Client                                        group.Client
	ClientEditor                                  bool
	ClientView, ClientManual                      bool
	ClientHistory                                 []group.ClientHistoryEntry
	ClientAction, ClientOlder, ClientLatest       string
	Jobs                                          []job
	Names                                         map[string]string
	MemoryChats                                   []group.MemoryChat
	Memory                                        []memoryRow
	MemoryFilter                                  group.MemoryFilter
	MemoryEdit                                    int64
	MemoryNext, MemoryBack, MemoryAction          string
	Selection, EditorText                         string
	Prompts                                       []ai.Prompt
}

type memoryRow struct {
	group.MemoryEntry
	EditURL, Preview string
}

func (s *Service) viewData(sess session, title string) dashboardData {
	return dashboardData{Title: title, CSRF: sess.csrf, Expiry: strconv.FormatInt(sess.expiry, 10), Location: s.Location}
}

func (s *Service) manage(w http.ResponseWriter, r *http.Request, sess session) {
	s.managementPage(w, r, sess, "")
}

func (s *Service) managementPage(w http.ResponseWriter, r *http.Request, sess session, message string) {
	ctx, query := r.Context(), r.URL.Query()
	data := s.viewData(sess, "")
	data.Message = message
	data.Saved = message == "" && query.Get("saved") == "1"
	var err error
	switch r.URL.Path {
	case "/tasks", "/reminders":
		data.Channels, err = s.Group.Channels(ctx)
		if err != nil {
			break
		}
		data.Names = make(map[string]string, len(data.Channels))
		for _, channel := range data.Channels {
			data.Names[channel.JID] = channel.Name
			if channel.Name == "" {
				data.Names[channel.JID] = channel.JID
			}
		}
		if r.URL.Path == "/tasks" {
			data.Title = "Tasks"
			data.Tasks, err = s.Group.TaskList(ctx)
		} else {
			data.Title = "Reminders"
			data.Reminders, err = s.Group.ReminderList(ctx)
			if err == nil {
				data.MeetingReminders, err = s.Group.MeetingReminders(ctx)
			}
			if err == nil {
				data.ClientReminders, err = s.Group.ClientReminders(ctx)
			}
		}
	case "/people":
		data.Title = "People"
		data.People, err = s.Group.People(ctx)
	case "/clients":
		data.Title = "Clients"
		err = s.loadClients(r, &data)
	case "/memory":
		data.Title = "Memory"
		err = s.loadMemory(r, &data)
	case "/knowledge":
		data.Title = "Knowledge base"
		data.Channels, err = s.Group.Channels(ctx)
		if err != nil {
			break
		}
		data.People, err = s.Group.People(ctx)
		if err == nil {
			data.Selection = query.Get("scope")
			if scope, target, ok := strings.Cut(data.Selection, ":"); ok {
				data.EditorText, err = s.Group.KnowledgeNotes(ctx, scope, target)
			}
		}
	case "/prompts":
		data.Title = "AI prompts"
		data.Prompts, err = (&ai.PromptStore{DB: s.DB}).List(ctx)
		if err == nil {
			data.Selection = query.Get("prompt")
			if data.Selection == "" {
				data.Selection = data.Prompts[0].Name
			}
			for _, prompt := range data.Prompts {
				if prompt.Name == data.Selection {
					data.EditorText = prompt.Instructions
					break
				}
			}
		}
	}
	status := http.StatusOK
	switch {
	case invalidManagementInput(err):
		data.Message, status = err.Error(), http.StatusBadRequest
	case err != nil:
		s.fail(w, err)
		return
	case message != "":
		status = http.StatusBadRequest
	}
	s.render(w, status, "dashboard.html", data)
}

func clientForm(r *http.Request) (group.Client, error) {
	form := r.PostForm
	c := group.Client{Name: form.Get("name"), Company: form.Get("company"), WhatsApp: form.Get("whatsapp"),
		Website: form.Get("website"), Project: form.Get("project")}
	if q := r.URL.Query(); q.Has("edit") {
		id, err := strconv.ParseInt(q.Get("edit"), 10, 64)
		if err != nil || id <= 0 {
			return group.Client{}, group.ErrUnknownClient
		}
		c.ID = id
	}
	return c, nil
}

func (s *Service) loadClients(r *http.Request, data *dashboardData) error {
	clients, err := s.Group.Clients(r.Context())
	if err != nil {
		return err
	}
	data.Clients = clients
	if q := r.URL.Query(); q.Has("view") {
		id, err := strconv.ParseInt(q.Get("view"), 10, 64)
		i := slices.IndexFunc(clients, func(c group.Client) bool { return c.ID == id })
		if err != nil || i < 0 {
			return group.ErrUnknownClient
		}
		data.Client = clients[i]
		data.ClientView = true
		data.ClientManual = q.Get("manual") == "1"
		before, _ := strconv.ParseInt(q.Get("before"), 10, 64)
		entries, err := s.Group.ClientHistory(r.Context(), id, max(before, 0), data.ClientManual)
		if err != nil {
			return err
		}
		data.ClientHistory = entries[:min(len(entries), group.ClientHistoryPageSize)]
		query := clientViewQuery(q)
		data.ClientAction = "/clients?" + query.Encode()
		if before > 0 {
			query.Del("before")
			data.ClientLatest = "/clients?" + query.Encode()
		}
		if len(entries) > group.ClientHistoryPageSize {
			query.Set("before", strconv.FormatInt(entries[group.ClientHistoryPageSize-1].ID, 10))
			data.ClientOlder = "/clients?" + query.Encode()
		}
		return nil
	}
	c, err := clientForm(r)
	if err != nil {
		return err
	}
	if c.ID != 0 {
		i := slices.IndexFunc(clients, func(existing group.Client) bool { return existing.ID == c.ID })
		if i == -1 {
			return group.ErrUnknownClient
		}
		if r.Method == http.MethodGet {
			c = clients[i]
		}
	}
	data.Client = c
	data.ClientEditor = c.ID != 0 || r.URL.Query().Has("new") || r.Method == http.MethodPost
	return nil
}

func clientViewQuery(q url.Values) url.Values {
	values := url.Values{"view": {q.Get("view")}}
	if q.Get("manual") == "1" {
		values.Set("manual", "1")
	}
	if before, err := strconv.ParseInt(q.Get("before"), 10, 64); err == nil && before > 0 {
		values.Set("before", q.Get("before"))
	}
	return values
}

func memoryQuery(filter group.MemoryFilter) url.Values {
	query := make(url.Values)
	if filter.Chat != "" {
		query.Set("chat", filter.Chat)
	}
	if filter.Person != "" {
		query.Set("person", filter.Person)
	}
	if filter.Search != "" {
		query.Set("q", filter.Search)
	}
	if filter.Before > 0 {
		query.Set("before", strconv.FormatInt(filter.Before, 10))
	}
	return query
}

func memoryFilter(query url.Values) group.MemoryFilter {
	before, _ := strconv.ParseInt(query.Get("before"), 10, 64)
	return group.MemoryFilter{Chat: query.Get("chat"), Person: query.Get("person"),
		Search: strings.TrimSpace(query.Get("q")), Before: max(0, before)}
}

func (s *Service) loadMemory(r *http.Request, data *dashboardData) error {
	ctx, query := r.Context(), r.URL.Query()
	var err error
	data.MemoryFilter = memoryFilter(query)
	data.MemoryChats, err = s.Group.MemoryChats(ctx)
	if err != nil {
		return err
	}
	data.People, err = s.Group.People(ctx)
	if err != nil {
		return err
	}
	entries, err := s.Group.MemoryEntries(ctx, data.MemoryFilter)
	if err != nil {
		return err
	}
	data.MemoryBack = "/memory?" + memoryQuery(data.MemoryFilter).Encode()
	for _, entry := range entries[:min(len(entries), group.MemoryPageSize)] {
		edit := memoryQuery(data.MemoryFilter)
		edit.Set("edit", strconv.FormatInt(entry.ID, 10))
		preview := []rune(strings.Join(strings.Fields(entry.Text), " "))
		text := string(preview)
		if len(preview) > 180 {
			text = string(preview[:180]) + "…"
		}
		data.Memory = append(data.Memory, memoryRow{entry, "/memory?" + edit.Encode(), text})
	}
	if len(entries) > group.MemoryPageSize {
		next := data.MemoryFilter
		next.Before = entries[group.MemoryPageSize-1].ID
		data.MemoryNext = "/memory?" + memoryQuery(next).Encode()
	}
	data.MemoryEdit, _ = strconv.ParseInt(query.Get("edit"), 10, 64)
	if data.MemoryEdit > 0 {
		data.EditorText, err = s.Group.MemoryText(ctx, data.MemoryEdit)
		if err != nil {
			data.MemoryEdit = 0
			return err
		}
		edit := memoryQuery(data.MemoryFilter)
		edit.Set("edit", strconv.FormatInt(data.MemoryEdit, 10))
		data.MemoryAction = "/memory?" + edit.Encode()
	}
	return nil
}

func invalidManagementInput(err error) bool {
	return errors.Is(err, group.ErrUnknownPerson) || errors.Is(err, group.ErrInvalidName) || errors.Is(err, group.ErrInvalidRole) ||
		errors.Is(err, group.ErrUnknownMemory) || errors.Is(err, group.ErrInvalidMemory) ||
		errors.Is(err, group.ErrUnknownGroup) || errors.Is(err, group.ErrInvalidKnowledge) ||
		errors.Is(err, ai.ErrInvalidPrompt) || group.IsClientInputError(err)
}

// Editing a name in a stale tab must not undo a role change, or vice versa.
func changedPersonField(form url.Values, key string) *string {
	original := "original_" + key
	if !form.Has(key) || form.Has(original) && form.Get(key) == form.Get(original) {
		return nil
	}
	return new(form.Get(key))
}

func (s *Service) saveManagement(w http.ResponseWriter, r *http.Request, sess session) {
	ctx, form := r.Context(), r.PostForm
	query := make(url.Values)
	var err error
	switch r.URL.Path {
	case "/people":
		err = s.Group.UpdatePerson(ctx, form.Get("person"), changedPersonField(form, "name"), changedPersonField(form, "role"))
	case "/clients":
		if q := r.URL.Query(); q.Has("view") {
			id, _ := strconv.ParseInt(q.Get("view"), 10, 64)
			entry, _ := strconv.ParseInt(form.Get("entry"), 10, 64)
			action := form.Get("action")
			if id <= 0 || entry <= 0 || (action != "handled" && action != "reopen") {
				err = group.ErrUnknownClientReply
				break
			}
			err = s.Group.SetClientReplyHandled(ctx, id, entry, action == "handled")
			query = clientViewQuery(q)
			break
		}
		var client group.Client
		client, err = clientForm(r)
		if err == nil {
			err = s.Group.SaveClient(ctx, client)
		}
	case "/memory":
		id, _ := strconv.ParseInt(r.URL.Query().Get("edit"), 10, 64)
		err = s.Group.SetMemoryEntry(ctx, id, form.Get("text"))
		query = memoryQuery(memoryFilter(r.URL.Query()))
	case "/knowledge":
		selection := r.URL.Query().Get("scope")
		scope, target, _ := strings.Cut(selection, ":")
		err = s.Group.SetKnowledgeNotes(ctx, scope, target, form.Get("notes"))
		query.Set("scope", selection)
	case "/prompts":
		name := r.URL.Query().Get("prompt")
		instructions := form.Get("instructions")
		if form.Get("reset") == "1" {
			instructions = ""
		}
		err = (&ai.PromptStore{DB: s.DB}).Set(ctx, name, instructions)
		query.Set("prompt", name)
	}
	if invalidManagementInput(err) {
		s.managementPage(w, r, sess, err.Error())
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	query.Set("saved", "1")
	http.Redirect(w, r, r.URL.Path+"?"+query.Encode(), http.StatusSeeOther)
}
