package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func setTestSymphonyConfig(t *testing.T, baseURL string, token string) {
	t.Helper()
	originalBaseURL, originalToken := symphonyBaseURL, symphonyAPIToken
	symphonyBaseURL, symphonyAPIToken = baseURL, token
	t.Cleanup(func() {
		symphonyBaseURL, symphonyAPIToken = originalBaseURL, originalToken
	})
}

func callSymphonyTool(t *testing.T, ctx context.Context, name string, rawArguments string) string {
	t.Helper()
	for _, spec := range symphonyLiveToolSpecs() {
		if spec.name == name {
			result, _ := spec.execute(ctx, liveFunctionCall{Name: name, Args: json.RawMessage(rawArguments)})
			return result
		}
	}
	t.Fatalf("unknown Symphony tool %q", name)
	return ""
}

func TestSymphonyLiveToolSpecsRequireBothConfigurationValues(t *testing.T) {
	cases := []struct {
		name    string
		baseURL string
		token   string
		want    bool
	}{
		{name: "both set", baseURL: "http://symphony.example", token: "token", want: true},
		{name: "missing base URL", baseURL: "", token: "token", want: false},
		{name: "missing token", baseURL: "http://symphony.example", token: "", want: false},
		{name: "both missing", baseURL: "", token: "", want: false},
	}
	symphonyNames := []string{
		"symphony_list_tickets",
		"symphony_read_ticket",
		"symphony_create_ticket",
		"symphony_add_comment",
		"symphony_ticket_action",
		"symphony_list_projects",
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			setTestSymphonyConfig(t, testCase.baseURL, testCase.token)
			session := &liveSession{config: liveSessionConfig{backend: &chatBackend{
				Name: "live", Live: true, Tools: true, Model: "gemini-live-1",
			}}}
			specsByName := map[string]liveToolSpec{}
			for _, spec := range session.liveToolSpecs() {
				specsByName[spec.name] = spec
			}
			declarationNames := map[string]bool{}
			for _, declaration := range session.liveToolDeclarations() {
				declarationNames[declaration.Name] = true
			}
			for _, name := range symphonyNames {
				spec, hasSpec := specsByName[name]
				if hasSpec != testCase.want || declarationNames[name] != testCase.want {
					t.Errorf("tool %s: spec=%v declaration=%v, want %v", name, hasSpec, declarationNames[name], testCase.want)
					continue
				}
				if !testCase.want {
					continue
				}
				if spec.kind != "Symphony request" || spec.timeout != liveSymphonyToolTimeout {
					t.Errorf("tool %s spec: kind=%q timeout=%v", name, spec.kind, spec.timeout)
				}
			}
			if !testCase.want {
				return
			}

			listTickets := specsByName["symphony_list_tickets"]
			if listTickets.parameters == nil || listTickets.parameters.Type != "object" {
				t.Fatalf("list tickets parameters: %#v", listTickets.parameters)
			}
			stateProperty := listTickets.parameters.Properties["state"]
			if stateProperty.Type != "string" || strings.Join(stateProperty.Enum, ",") != "Draft,In Progress,Needs Input,QA,Parked,Done" {
				t.Errorf("list tickets state property: %#v", stateProperty)
			}
			if query := listTickets.parameters.Properties["query"]; query.Type != "string" || query.Description == "" {
				t.Errorf("list tickets query property: %#v", query)
			}
			if len(listTickets.parameters.Required) != 0 {
				t.Errorf("list tickets required: %#v, want none", listTickets.parameters.Required)
			}

			readTicket := specsByName["symphony_read_ticket"]
			if readTicket.parameters == nil || strings.Join(readTicket.parameters.Required, ",") != "ticket_id" {
				t.Errorf("read ticket parameters: %#v", readTicket.parameters)
			}
			if id := readTicket.parameters.Properties["ticket_id"]; id.Type != "string" {
				t.Errorf("read ticket ticket_id property: %#v", id)
			}

			createTicket := specsByName["symphony_create_ticket"]
			if createTicket.parameters == nil || strings.Join(createTicket.parameters.Required, ",") != "title,description,project" {
				t.Errorf("create ticket parameters: %#v", createTicket.parameters)
			}
			if start := createTicket.parameters.Properties["start"]; start.Type != "boolean" {
				t.Errorf("create ticket start property: %#v", start)
			}
			createDeclaration, err := json.Marshal(createTicket.declaration())
			if err != nil {
				t.Fatalf("marshal create ticket declaration: %v", err)
			}
			if !strings.Contains(string(createDeclaration), `"type":"boolean"`) {
				t.Errorf("create ticket declaration does not encode a boolean: %s", createDeclaration)
			}

			addComment := specsByName["symphony_add_comment"]
			if addComment.parameters == nil || strings.Join(addComment.parameters.Required, ",") != "ticket_id,body" {
				t.Errorf("add comment parameters: %#v", addComment.parameters)
			}

			ticketAction := specsByName["symphony_ticket_action"]
			if ticketAction.parameters == nil || strings.Join(ticketAction.parameters.Required, ",") != "ticket_id,action" {
				t.Errorf("ticket action parameters: %#v", ticketAction.parameters)
			}
			if action := ticketAction.parameters.Properties["action"]; action.Type != "string" || strings.Join(action.Enum, ",") != "done,park,start" {
				t.Errorf("ticket action action property: %#v", action)
			}
			for _, wantText := range []string{"start", "confirm with the user", "wait for their spoken yes", "runs an agent", "done or park"} {
				if !strings.Contains(ticketAction.description, wantText) {
					t.Errorf("ticket action description missing %q: %q", wantText, ticketAction.description)
				}
			}

			listProjects := specsByName["symphony_list_projects"]
			if listProjects.parameters == nil || listProjects.parameters.Properties == nil || len(listProjects.parameters.Properties) != 0 {
				t.Errorf("list projects parameters: %#v", listProjects.parameters)
			}
			listProjectsDeclaration, err := json.Marshal(listProjects.declaration())
			if err != nil {
				t.Fatalf("marshal list projects declaration: %v", err)
			}
			if !strings.Contains(string(listProjectsDeclaration), `"properties":{}`) {
				t.Errorf("list projects declaration does not encode empty properties: %s", listProjectsDeclaration)
			}

			for _, wantText := range []string{"unread or Needs Input", "last agent comment", "Needs Input tickets \"open\" tickets"} {
				if !strings.Contains(listTickets.description, wantText) {
					t.Errorf("list tickets description missing %q: %q", wantText, listTickets.description)
				}
			}
			for _, wantText := range []string{"last agent comment", "summarized if long", "do not read the title or description unless asked"} {
				if !strings.Contains(readTicket.description, wantText) {
					t.Errorf("read ticket description missing %q: %q", wantText, readTicket.description)
				}
			}
			for _, spec := range specsByName {
				if strings.Contains(spec.description, "ask_stavrobot") {
					t.Errorf("tool %s description still mentions ask_stavrobot: %q", spec.name, spec.description)
				}
			}
		})
	}
}

type recordedSymphonyRequest struct {
	method        string
	path          string
	query         url.Values
	authorization string
	contentType   string
	body          string
}

func TestSymphonyToolsClientAndResults(t *testing.T) {
	const token = "symphony-test-token"
	var requestsMutex sync.Mutex
	var requests []recordedSymphonyRequest
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		bodyBytes, _ := io.ReadAll(request.Body)
		requestsMutex.Lock()
		requests = append(requests, recordedSymphonyRequest{
			method:        request.Method,
			path:          request.URL.Path,
			query:         request.URL.Query(),
			authorization: request.Header.Get("Authorization"),
			contentType:   request.Header.Get("Content-Type"),
			body:          string(bodyBytes),
		})
		requestsMutex.Unlock()
		if request.Header.Get("Authorization") != "Bearer "+token {
			http.Error(writer, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case request.Method == http.MethodGet && request.URL.Path == "/api/v1/tickets":
			writer.Write([]byte(`{"tickets":[{"id":"SYM-1","title":"Fix lights","state":"Needs Input","repo_url":"acme/widgets","unread":true}]}`))
		case request.Method == http.MethodGet && request.URL.Path == "/api/v1/tickets/SYM-7":
			writer.Write([]byte(`{"id":"SYM-7","title":"Lights","state":"Needs Input","repo_url":"acme/widgets","description":"Fix the lights","allowed_actions":["done","park"],"comments":[{"id":"c1","author":"human","kind":null,"unread":true,"body":"Any update?"},{"id":"c2","author":"agent","kind":"final","unread":true,"body":"Done.\n\n*Symphony · final*"},{"id":"c3","author":"agent","kind":"workspace","unread":true,"body":"workspace notice"},{"id":"c4","author":"agent","kind":"restart","unread":true,"body":"No reply needed, restarting."}]}`))
		case request.Method == http.MethodGet && request.URL.Path == "/api/v1/tickets/SYM-EMPTY":
			writer.Write([]byte(`{"id":"SYM-EMPTY","title":"Empty","state":"Parked","repo_url":"acme/widgets","description":"","allowed_actions":[],"comments":[{"author":"agent","kind":"restart","body":"No reply needed."}]}`))
		case request.Method == http.MethodGet && request.URL.Path == "/api/v1/tickets/SYM-LEAK":
			writer.Write([]byte(`{"id":"SYM-LEAK","title":"Leaks ` + token + `","state":"Done","repo_url":"acme/widgets","description":"","allowed_actions":[],"comments":[]}`))
		case request.Method == http.MethodPost && request.URL.Path == "/api/v1/tickets":
			var payload struct {
				Title       string `json:"title"`
				Description string `json:"description"`
				RepoURL     string `json:"repo_url"`
				Start       bool   `json:"start"`
			}
			json.Unmarshal(bodyBytes, &payload)
			state := "Draft"
			if payload.Start {
				state = "In Progress"
			}
			fmt.Fprintf(writer, `{"id":"SYM-9","state":%q,"repo_url":%q}`, state, payload.RepoURL)
		case request.Method == http.MethodPost && request.URL.Path == "/api/v1/tickets/SYM-7/comments":
			writer.Write([]byte(`{}`))
		case request.Method == http.MethodPost && request.URL.Path == "/api/v1/tickets/SYM-7/actions":
			var payload struct {
				Action string `json:"action"`
			}
			json.Unmarshal(bodyBytes, &payload)
			state := "Parked"
			if payload.Action == "done" {
				state = "Done"
			}
			fmt.Fprintf(writer, `{"state":%q}`, state)
		case request.Method == http.MethodPost && request.URL.Path == "/api/v1/tickets/SYM-7/start":
			writer.Write([]byte(`{"id":"SYM-7","title":"Lights","state":"In Progress","repo_url":"acme/widgets","description":"Fix the lights","allowed_actions":[],"comments":[]}`))
		case request.Method == http.MethodGet && request.URL.Path == "/api/v1/projects":
			writer.Write([]byte(`{"projects":[{"name":"Widgets","repo_url":"acme/widgets"},{"name":"Server","repo_url":"git@example:acme/server.git"}]}`))
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	setTestSymphonyConfig(t, server.URL+"/", token)

	lastRequest := func(t *testing.T) recordedSymphonyRequest {
		t.Helper()
		requestsMutex.Lock()
		defer requestsMutex.Unlock()
		if len(requests) == 0 {
			t.Fatal("no Symphony request recorded")
		}
		return requests[len(requests)-1]
	}
	requestCount := func() int {
		requestsMutex.Lock()
		defer requestsMutex.Unlock()
		return len(requests)
	}
	ctx := context.Background()

	beforeCalls := statusToolCalls.Load()
	result := callSymphonyTool(t, ctx, "symphony_list_tickets", `{"state":" Needs Input ","query":" fix lights "}`)
	if statusToolCalls.Load() != beforeCalls+1 {
		t.Errorf("statusToolCalls: got %d, want %d", statusToolCalls.Load(), beforeCalls+1)
	}
	if want := `[{"id":"SYM-1","title":"Fix lights","state":"Needs Input","project":"acme/widgets","unread":true}]`; result != want {
		t.Errorf("list tickets result: got %s, want %s", result, want)
	}
	request := lastRequest(t)
	if request.method != http.MethodGet || request.path != "/api/v1/tickets" || request.query.Get("state") != "Needs Input" || request.query.Get("q") != "fix lights" {
		t.Errorf("list tickets request: %+v", request)
	}
	if request.authorization != "Bearer "+token {
		t.Errorf("list tickets authorization: got %q", request.authorization)
	}

	result = callSymphonyTool(t, ctx, "symphony_list_tickets", `{}`)
	if result != `[{"id":"SYM-1","title":"Fix lights","state":"Needs Input","project":"acme/widgets","unread":true}]` {
		t.Errorf("list tickets without filters result: %s", result)
	}
	if request := lastRequest(t); request.query.Encode() != "" {
		t.Errorf("list tickets without filters query: %v", request.query)
	}

	result = callSymphonyTool(t, ctx, "symphony_read_ticket", `{"ticket_id":" SYM-7 "}`)
	if want := `{"id":"SYM-7","title":"Lights","state":"Needs Input","project":"acme/widgets","description":"Fix the lights","allowed_actions":["done","park"],"last_agent_comment":"Done."}`; result != want {
		t.Errorf("read ticket result: got %s, want %s", result, want)
	}
	if request := lastRequest(t); request.path != "/api/v1/tickets/SYM-7" {
		t.Errorf("read ticket path: %q", request.path)
	}
	result = callSymphonyTool(t, ctx, "symphony_read_ticket", `{"ticket_id":"SYM-EMPTY"}`)
	if want := `{"id":"SYM-EMPTY","title":"Empty","state":"Parked","project":"acme/widgets","description":"","allowed_actions":[],"last_agent_comment":null}`; result != want {
		t.Errorf("read ticket with no agent reply: got %s, want %s", result, want)
	}
	result = callSymphonyTool(t, ctx, "symphony_read_ticket", `{"ticket_id":"SYM-LEAK"}`)
	if strings.Contains(result, token) || !strings.Contains(result, `"title":"Leaks [redacted]"`) {
		t.Errorf("successful result did not redact the token: %s", result)
	}
	beforeMissing := requestCount()
	if result := callSymphonyTool(t, ctx, "symphony_read_ticket", `{}`); result != "No ticket ID was given." {
		t.Errorf("read ticket missing id: got %q", result)
	}
	if requestCount() != beforeMissing {
		t.Error("read ticket without an id still called Symphony")
	}

	result = callSymphonyTool(t, ctx, "symphony_create_ticket", `{"title":" New ","description":" Do it ","project":" acme/widgets "}`)
	if result != `{"id":"SYM-9","state":"In Progress"}` {
		t.Errorf("create ticket result: %s", result)
	}
	request = lastRequest(t)
	if request.method != http.MethodPost || request.path != "/api/v1/tickets" || request.contentType != "application/json" {
		t.Errorf("create ticket request: %+v", request)
	}
	var createPayload struct {
		Title       string `json:"title"`
		Description string `json:"description"`
		RepoURL     string `json:"repo_url"`
		Start       *bool  `json:"start"`
	}
	if err := json.Unmarshal([]byte(request.body), &createPayload); err != nil {
		t.Fatalf("parse create ticket request body: %v", err)
	}
	if createPayload.Title != "New" || createPayload.Description != "Do it" || createPayload.RepoURL != "acme/widgets" || createPayload.Start == nil || !*createPayload.Start {
		t.Errorf("create ticket payload: %+v", createPayload)
	}
	result = callSymphonyTool(t, ctx, "symphony_create_ticket", `{"title":"Draft","description":"Later","project":"acme/widgets","start":false}`)
	if result != `{"id":"SYM-9","state":"Draft"}` {
		t.Errorf("create draft ticket result: %s", result)
	}
	request = lastRequest(t)
	createPayload.Start = nil
	if err := json.Unmarshal([]byte(request.body), &createPayload); err != nil {
		t.Fatalf("parse draft ticket request body: %v", err)
	}
	if createPayload.Start == nil || *createPayload.Start {
		t.Errorf("draft ticket payload start: %+v", createPayload)
	}

	keys := make([]string, 0, 2)
	for i := 0; i < 2; i++ {
		if result := callSymphonyTool(t, ctx, "symphony_add_comment", `{"ticket_id":"SYM-7","body":" Hello "}`); result != "Comment posted to SYM-7." {
			t.Fatalf("add comment result: %s", result)
		}
		request := lastRequest(t)
		if request.method != http.MethodPost || request.path != "/api/v1/tickets/SYM-7/comments" || request.contentType != "application/json" {
			t.Errorf("add comment request: %+v", request)
		}
		var payload struct {
			Body           string `json:"body"`
			IdempotencyKey string `json:"idempotency_key"`
		}
		if err := json.Unmarshal([]byte(request.body), &payload); err != nil {
			t.Fatalf("parse add comment body: %v", err)
		}
		if payload.Body != "Hello" {
			t.Errorf("add comment body: got %q, want Hello", payload.Body)
		}
		if len(payload.IdempotencyKey) != 36 || payload.IdempotencyKey[14] != '4' ||
			!strings.ContainsRune("89ab", rune(payload.IdempotencyKey[19])) {
			t.Errorf("add comment idempotency key: got %q, want a UUID v4", payload.IdempotencyKey)
		}
		keys = append(keys, payload.IdempotencyKey)
	}
	if keys[0] == keys[1] {
		t.Errorf("two comments reused the idempotency key %q", keys[0])
	}

	result = callSymphonyTool(t, ctx, "symphony_ticket_action", `{"ticket_id":"SYM-7","action":"done"}`)
	if result != `{"id":"SYM-7","state":"Done"}` {
		t.Errorf("ticket action done result: %s", result)
	}
	request = lastRequest(t)
	if request.path != "/api/v1/tickets/SYM-7/actions" || request.body != `{"action":"done"}` {
		t.Errorf("ticket action done request: %+v", request)
	}
	result = callSymphonyTool(t, ctx, "symphony_ticket_action", `{"ticket_id":"SYM-7","action":"park"}`)
	if result != `{"id":"SYM-7","state":"Parked"}` {
		t.Errorf("ticket action park result: %s", result)
	}
	request = lastRequest(t)
	if request.path != "/api/v1/tickets/SYM-7/actions" || request.body != `{"action":"park"}` {
		t.Errorf("ticket action park request: %+v", request)
	}
	result = callSymphonyTool(t, ctx, "symphony_ticket_action", `{"ticket_id":"SYM-7","action":"start"}`)
	if result != `{"id":"SYM-7","state":"In Progress"}` {
		t.Errorf("ticket action start result: %s", result)
	}
	request = lastRequest(t)
	if request.method != http.MethodPost || request.path != "/api/v1/tickets/SYM-7/start" || request.body != "{}" {
		t.Errorf("ticket action start request: %+v", request)
	}
	beforeInvalidAction := requestCount()
	if result := callSymphonyTool(t, ctx, "symphony_ticket_action", `{"ticket_id":"SYM-7","action":"stop"}`); result != "Symphony ticket action must be done, park or start." {
		t.Errorf("invalid ticket action result: %q", result)
	}
	if requestCount() != beforeInvalidAction {
		t.Error("invalid ticket action still called Symphony")
	}

	result = callSymphonyTool(t, ctx, "symphony_list_projects", `{}`)
	if want := `[{"name":"Widgets","repo_url":"acme/widgets"},{"name":"Server","repo_url":"git@example:acme/server.git"}]`; result != want {
		t.Errorf("list projects result: got %s, want %s", result, want)
	}
	request = lastRequest(t)
	if request.method != http.MethodGet || request.path != "/api/v1/projects" {
		t.Errorf("list projects request: %+v", request)
	}
}

func TestSymphonyToolErrorsRedactTokenAndAppendHint(t *testing.T) {
	const token = "symphony-secret-token"
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer "+token {
			http.Error(writer, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch request.URL.Path {
		case "/api/v1/tickets/SYM-999":
			writer.WriteHeader(http.StatusNotFound)
			writer.Write([]byte(`{"error":"Ticket SYM-999 not found for ` + token + `","hint":"Use symphony_list_tickets with ` + token + `"}`))
		case "/api/v1/tickets/SYM-500":
			writer.WriteHeader(http.StatusInternalServerError)
			writer.Write([]byte("not json"))
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	setTestSymphonyConfig(t, server.URL, token)

	originalLogOutput := log.Writer()
	t.Cleanup(func() { log.SetOutput(originalLogOutput) })
	logBuffer := &safeBuffer{}
	log.SetOutput(logBuffer)

	result := callSymphonyTool(t, context.Background(), "symphony_read_ticket", `{"ticket_id":"SYM-999"}`)
	if want := "Ticket SYM-999 not found for [redacted] Use symphony_list_tickets with [redacted]"; result != want {
		t.Errorf("Symphony API error result: got %q, want %q", result, want)
	}
	if strings.Contains(result, token) {
		t.Errorf("Symphony API error leaked the token: %q", result)
	}
	if logged := string(logBuffer.snapshot()); strings.Contains(logged, token) || !strings.Contains(logged, "Symphony tool symphony_read_ticket failed") {
		t.Errorf("Symphony error log: %q", logged)
	}

	result = callSymphonyTool(t, context.Background(), "symphony_read_ticket", `{"ticket_id":"SYM-500"}`)
	if result != "Symphony answered 500" {
		t.Errorf("Symphony non-JSON error result: got %q, want Symphony answered 500", result)
	}
}

func TestSymphonyClientDoesNotFollowRedirects(t *testing.T) {
	const token = "redirect-secret-token"
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		writer.Write([]byte(`{"projects":[]}`))
	}))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, target.URL+"/api/v1/projects", http.StatusFound)
	}))
	defer redirect.Close()
	setTestSymphonyConfig(t, redirect.URL, token)

	result := callSymphonyTool(t, context.Background(), "symphony_list_projects", `{}`)
	if result != "Symphony answered 302" {
		t.Errorf("redirect result: got %q, want Symphony answered 302", result)
	}
	if targetHits.Load() != 0 {
		t.Errorf("Symphony client followed a redirect (%d target hits)", targetHits.Load())
	}
}

func TestSymphonyTicketIDStaysOnePathSegment(t *testing.T) {
	paths := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		paths <- request.URL.EscapedPath()
		writer.Write([]byte(`{"id":"SYM-1","title":"T","state":"Needs Input","repo_url":"acme/widgets","description":"","allowed_actions":[],"comments":[]}`))
	}))
	defer server.Close()
	setTestSymphonyConfig(t, server.URL, "token")

	for _, ticketID := range []string{"../projects", "SYM-1/x"} {
		callSymphonyTool(t, context.Background(), "symphony_read_ticket", `{"ticket_id":"`+ticketID+`"}`)
		want := "/api/v1/tickets/" + url.PathEscape(ticketID)
		if got := <-paths; got != want {
			t.Errorf("ticket ID %q path: got %q, want %q", ticketID, got, want)
		}
	}
}

func TestSymphonyCommentSelectionHelpers(t *testing.T) {
	stringPointer := func(value string) *string { return &value }
	endsTurnCases := []struct {
		kind string
		ok   bool
	}{
		{kind: "final", ok: true},
		{kind: "final:opus", ok: true},
		{kind: "context: 123 tokens", ok: true},
		{kind: "error", ok: true},
		{kind: "cleanup", ok: true},
		{kind: "qa", ok: true},
		{kind: "restart", ok: true},
		{kind: "workspace", ok: false},
		{kind: "attachments", ok: false},
		{kind: "ignored", ok: false},
		{kind: "", ok: false},
	}
	for _, testCase := range endsTurnCases {
		if got := symphonyCommentEndsTurn(stringPointer(testCase.kind)); got != testCase.ok {
			t.Errorf("symphonyCommentEndsTurn(%q): got %v, want %v", testCase.kind, got, testCase.ok)
		}
	}
	if symphonyCommentEndsTurn(nil) {
		t.Error("symphonyCommentEndsTurn(nil) = true, want false")
	}

	stripCases := []struct {
		body string
		want string
	}{
		{body: "Hello\n\n*Symphony · final*", want: "Hello"},
		{body: "Hello\n*Symphony · work*", want: "Hello"},
		{body: "Hello", want: "Hello"},
		{body: "Hello\n*Symphony · final* \n", want: "Hello"},
		{body: "*Symphony · final*", want: ""},
		{body: "Hello *Symphony · final*", want: "Hello *Symphony · final*"},
		{body: "Hello\n*Symphony · final", want: "Hello\n*Symphony · final"},
	}
	for _, testCase := range stripCases {
		if got := stripSymphonyFooter(testCase.body); got != testCase.want {
			t.Errorf("stripSymphonyFooter(%q): got %q, want %q", testCase.body, got, testCase.want)
		}
	}

	restart := symphonyComment{Kind: stringPointer("restart"), Body: "No Reply Needed, continuing."}
	if !isRestartNoReplyNeeded(restart) {
		t.Error("restart comment saying no reply needed was not skipped")
	}
	if isRestartNoReplyNeeded(symphonyComment{Kind: stringPointer("final"), Body: "No reply needed."}) {
		t.Error("final comment was treated as restart notice")
	}
	if isRestartNoReplyNeeded(symphonyComment{Kind: stringPointer("restart"), Body: "Continuing."}) {
		t.Error("restart comment requesting a reply was skipped")
	}
	if isRestartNoReplyNeeded(symphonyComment{Body: "No reply needed."}) {
		t.Error("comment without a kind was treated as restart notice")
	}
}

func TestLiveSessionSymphonyTools(t *testing.T) {
	t.Run("declares and runs Symphony tools", func(t *testing.T) {
		const token = "live-symphony-token"
		symphonyServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if request.Header.Get("Authorization") != "Bearer "+token || request.URL.Path != "/api/v1/projects" {
				http.NotFound(writer, request)
				return
			}
			writer.Write([]byte(`{"projects":[{"name":"Widgets","repo_url":"acme/widgets"}]}`))
		}))
		defer symphonyServer.Close()
		setTestSymphonyConfig(t, symphonyServer.URL, token)

		session, fake, conn, _, setup := startTestLiveSession(t, true, 5*time.Second, 8)
		names := declarationNames(liveSetupDeclarations(t, setup))
		for _, name := range []string{
			"symphony_list_tickets", "symphony_read_ticket", "symphony_create_ticket",
			"symphony_add_comment", "symphony_ticket_action", "symphony_list_projects",
		} {
			if !names[name] {
				t.Errorf("setup is missing Symphony tool %q", name)
			}
		}

		beforeCalls := statusToolCalls.Load()
		writeFakeServerMessage(t, conn, map[string]any{
			"toolCall": map[string]any{
				"functionCalls": []any{map[string]any{
					"id":   "call-sym-1",
					"name": "symphony_list_projects",
					"args": map[string]any{},
				}},
			},
		})
		responseMessage := fake.waitClientMessage(t)
		responses := responseMessage["toolResponse"].(map[string]any)["functionResponses"].([]any)
		if len(responses) != 1 {
			t.Fatalf("Symphony tool responses: got %d, want 1", len(responses))
		}
		response := responses[0].(map[string]any)
		if response["id"] != "call-sym-1" || response["name"] != "symphony_list_projects" {
			t.Errorf("Symphony tool response: %#v", response)
		}
		if result := response["response"].(map[string]any)["result"].(string); result != `[{"name":"Widgets","repo_url":"acme/widgets"}]` {
			t.Errorf("Symphony tool result: %q", result)
		}
		if statusToolCalls.Load() != beforeCalls+1 {
			t.Errorf("statusToolCalls: got %d, want %d", statusToolCalls.Load(), beforeCalls+1)
		}
		select {
		case <-session.done():
			t.Fatalf("session ended after a Symphony tool call: %v", session.err())
		default:
		}
	})

	t.Run("timeout names the Symphony tool kind", func(t *testing.T) {
		originalTimeout := liveSymphonyToolTimeout
		t.Cleanup(func() { liveSymphonyToolTimeout = originalTimeout })
		liveSymphonyToolTimeout = 50 * time.Millisecond

		const token = "timeout-symphony-token"
		requestStarted := make(chan struct{})
		symphonyServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			close(requestStarted)
			<-request.Context().Done()
		}))
		defer symphonyServer.Close()
		setTestSymphonyConfig(t, symphonyServer.URL, token)

		session, fake, conn, _, _ := startTestLiveSession(t, true, 5*time.Second, 8)
		writeFakeServerMessage(t, conn, map[string]any{
			"toolCall": map[string]any{
				"functionCalls": []any{map[string]any{
					"id":   "call-sym-timeout",
					"name": "symphony_read_ticket",
					"args": map[string]any{"ticket_id": "SYM-1"},
				}},
			},
		})
		select {
		case <-requestStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("Symphony tool request did not start")
		}
		responseMessage := fake.waitClientMessage(t)
		responses := responseMessage["toolResponse"].(map[string]any)["functionResponses"].([]any)
		if len(responses) != 1 {
			t.Fatalf("Symphony timeout responses: got %d, want 1", len(responses))
		}
		response := responses[0].(map[string]any)
		if result := response["response"].(map[string]any)["result"].(string); result != "failed: Symphony request timed out" {
			t.Errorf("Symphony timeout result: got %q, want failed: Symphony request timed out", result)
		}
		select {
		case <-session.done():
			t.Fatalf("session ended after Symphony tool timeout: %v", session.err())
		default:
		}
	})
}
