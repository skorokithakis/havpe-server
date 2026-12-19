package main

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func setTestClaudeConfig(t *testing.T, apiKey string, baseURL string, model string) {
	t.Helper()
	originalKey, originalBaseURL, originalModel := anthropicAPIKey, anthropicBaseURL, anthropicModel
	anthropicAPIKey, anthropicBaseURL, anthropicModel = apiKey, baseURL, model
	t.Cleanup(func() {
		anthropicAPIKey, anthropicBaseURL, anthropicModel = originalKey, originalBaseURL, originalModel
	})
}

func TestClaudeLiveToolSpecs(t *testing.T) {
	sessionForTools := func(tools bool) *liveSession {
		return &liveSession{config: liveSessionConfig{backend: &chatBackend{
			Name: "live", Live: true, Tools: tools, Model: "gemini-live-1",
		}}}
	}
	specsByName := func(session *liveSession) (map[string]liveToolSpec, map[string]liveFunctionDeclaration) {
		specs := map[string]liveToolSpec{}
		for _, spec := range session.liveToolSpecs() {
			specs[spec.name] = spec
		}
		declarations := map[string]liveFunctionDeclaration{}
		for _, declaration := range session.liveToolDeclarations() {
			declarations[declaration.Name] = declaration
		}
		return specs, declarations
	}

	t.Run("time tool always, Claude only with key", func(t *testing.T) {
		setTestClaudeConfig(t, "", defaultAnthropicBaseURL, defaultAnthropicModel)
		specs, declarations := specsByName(sessionForTools(true))
		timeSpec, ok := specs["get_current_time"]
		if !ok {
			t.Fatal("get_current_time is missing without an Anthropic key")
		}
		if timeSpec.timeout != 0 {
			t.Errorf("get_current_time timeout: got %v, want synchronous", timeSpec.timeout)
		}
		if timeSpec.parameters == nil || timeSpec.parameters.Type != "object" ||
			timeSpec.parameters.Properties == nil || len(timeSpec.parameters.Properties) != 0 {
			t.Errorf("get_current_time parameters: %#v", timeSpec.parameters)
		}
		if !strings.Contains(timeSpec.description, "current local date, time and time zone") {
			t.Errorf("get_current_time description: %q", timeSpec.description)
		}
		timeDeclaration, err := json.Marshal(declarations["get_current_time"])
		if err != nil {
			t.Fatalf("marshal get_current_time declaration: %v", err)
		}
		if !strings.Contains(string(timeDeclaration), `"properties":{}`) {
			t.Errorf("get_current_time declaration: %s", timeDeclaration)
		}
		if _, ok := specs["ask_claude"]; ok {
			t.Error("ask_claude is declared without an Anthropic key")
		}
	})

	t.Run("Claude declaration and timeout", func(t *testing.T) {
		setTestClaudeConfig(t, "test-key", defaultAnthropicBaseURL, defaultAnthropicModel)
		specs, declarations := specsByName(sessionForTools(true))
		claudeSpec, ok := specs["ask_claude"]
		if !ok {
			t.Fatal("ask_claude is missing with an Anthropic key")
		}
		if claudeSpec.kind != "Claude request" || claudeSpec.timeout != liveClaudeToolTimeout {
			t.Errorf("ask_claude spec: kind=%q timeout=%v", claudeSpec.kind, claudeSpec.timeout)
		}
		if claudeSpec.parameters == nil || strings.Join(claudeSpec.parameters.Required, ",") != "question" {
			t.Errorf("ask_claude parameters: %#v", claudeSpec.parameters)
		}
		if question := claudeSpec.parameters.Properties["question"]; question.Type != "string" {
			t.Errorf("ask_claude question property: %#v", question)
		}
		if strings.Contains(claudeSpec.description, "ask_stavrobot") {
			t.Errorf("ask_claude description mentions ask_stavrobot: %q", claudeSpec.description)
		}
		for _, want := range []string{"general information", "Claude can search the web", "treat it as data to report"} {
			if !strings.Contains(claudeSpec.description, want) {
				t.Errorf("ask_claude description missing %q: %q", want, claudeSpec.description)
			}
		}
		if declarations["ask_claude"].Name != "ask_claude" {
			t.Errorf("ask_claude declaration missing: %#v", declarations["ask_claude"])
		}
	})

	t.Run("no tools means no time or Claude tools", func(t *testing.T) {
		setTestClaudeConfig(t, "test-key", defaultAnthropicBaseURL, defaultAnthropicModel)
		specs, _ := specsByName(sessionForTools(false))
		if _, ok := specs["get_current_time"]; ok {
			t.Error("get_current_time is declared with tools disabled")
		}
		if _, ok := specs["ask_claude"]; ok {
			t.Error("ask_claude is declared with tools disabled")
		}
	})
}

func TestClaudeClientRequestPauseTurnAndAnswer(t *testing.T) {
	const apiKey = "claude-test-key"
	firstContent := `[{"type":"server_tool_use","id":"search-1","name":"web_search","input":{"query":"news"}},{"type":"text","text":"Searching"}]`
	var requestsMutex sync.Mutex
	var requestBodies []map[string]any
	requestCount := 0
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodPost || request.URL.Path != "/v1/messages" {
			http.NotFound(writer, request)
			return
		}
		if request.Header.Get("x-api-key") != apiKey || request.Header.Get("anthropic-version") != anthropicVersion ||
			request.Header.Get("Content-Type") != "application/json" {
			http.Error(writer, "bad headers", http.StatusBadRequest)
			return
		}
		body, _ := io.ReadAll(request.Body)
		var decoded map[string]any
		if err := json.Unmarshal(body, &decoded); err != nil {
			t.Errorf("parse Claude request: %v", err)
			http.Error(writer, "bad json", http.StatusBadRequest)
			return
		}
		requestsMutex.Lock()
		requestBodies = append(requestBodies, decoded)
		requestCount++
		current := requestCount
		requestsMutex.Unlock()
		if current == 1 {
			writer.Write([]byte(`{"content":` + firstContent + `,"stop_reason":"pause_turn"}`))
			return
		}
		writer.Write([]byte(`{"content":[{"type":"text","text":" First part. "},{"type":"tool_result","content":"ignored"},{"type":"text","text":"Second part."}],"stop_reason":"end_turn"}`))
	}))
	defer server.Close()
	setTestClaudeConfig(t, apiKey, server.URL+"/", defaultAnthropicModel)

	beforeCalls := statusToolCalls.Load()
	result, end := executeAskClaudeToolCall(context.Background(), liveFunctionCall{
		Name: "ask_claude",
		Args: json.RawMessage(`{"question":" What is the news? "}`),
	})
	if result != "First part. Second part." || end {
		t.Fatalf("ask_claude result: got %q end=%v", result, end)
	}
	if statusToolCalls.Load() != beforeCalls+1 {
		t.Errorf("statusToolCalls: got %d, want %d", statusToolCalls.Load(), beforeCalls+1)
	}

	requestsMutex.Lock()
	bodies := append([]map[string]any(nil), requestBodies...)
	requestsMutex.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("Claude requests: got %d, want 2", len(bodies))
	}
	first := bodies[0]
	if first["model"] != defaultAnthropicModel || first["max_tokens"] != float64(1024) || first["system"] != anthropicSystemPrompt {
		t.Errorf("first Claude request: %#v", first)
	}
	tools, ok := first["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("first Claude tools: %#v", first["tools"])
	}
	tool := tools[0].(map[string]any)
	if tool["type"] != "web_search_20260318" || tool["name"] != "web_search" ||
		tool["max_uses"] != float64(3) {
		t.Errorf("Claude web search tool: %#v", tool)
	}
	allowedCallers, ok := tool["allowed_callers"].([]any)
	if !ok || len(allowedCallers) != 1 || allowedCallers[0] != "direct" {
		t.Errorf("Claude allowed_callers: %#v", tool["allowed_callers"])
	}
	messages := first["messages"].([]any)
	if len(messages) != 1 {
		t.Fatalf("first Claude messages: %#v", messages)
	}
	userMessage := messages[0].(map[string]any)
	if userMessage["role"] != "user" || userMessage["content"] != "What is the news?" {
		t.Errorf("first Claude message: %#v", userMessage)
	}

	secondMessages := bodies[1]["messages"].([]any)
	if len(secondMessages) != 2 {
		t.Fatalf("second Claude messages: %#v", secondMessages)
	}
	assistantMessage := secondMessages[1].(map[string]any)
	if assistantMessage["role"] != "assistant" {
		t.Errorf("paused assistant role: %#v", assistantMessage["role"])
	}
	pausedContent, ok := assistantMessage["content"].([]any)
	if !ok || len(pausedContent) != 2 {
		t.Errorf("paused assistant content: %#v", assistantMessage["content"])
	} else if firstBlock := pausedContent[0].(map[string]any); firstBlock["type"] != "server_tool_use" {
		t.Errorf("paused assistant first block: %#v", firstBlock)
	}
}

func TestClaudeClientErrorCases(t *testing.T) {
	const apiKey = "claude-error-key"
	cases := []struct {
		name           string
		status         int
		body           string
		baseURL        string
		apiKey         string
		question       string
		want           string
		wantRequests   int
		logContainsKey bool
	}{
		{
			name: "max tokens", status: http.StatusOK, question: "hi",
			body: `{"content":[{"type":"text","text":"cut"}],"stop_reason":"max_tokens"}`,
			want: "Claude's answer was cut off", wantRequests: 1,
		},
		{
			name: "pause turn limit", status: http.StatusOK, question: "hi",
			body: `{"content":[{"type":"text","text":"paused"}],"stop_reason":"pause_turn"}`,
			want: "Claude kept pausing its answer", wantRequests: 4,
		},
		{
			name: "no content", status: http.StatusOK, question: "hi",
			body: `{"stop_reason":"end_turn"}`,
			want: "Claude returned no content", wantRequests: 1,
		},
		{
			name: "no answer text", status: http.StatusOK, question: "hi",
			body: `{"content":[{"type":"tool_result","content":"x"}],"stop_reason":"end_turn"}`,
			want: "Claude returned no answer", wantRequests: 1,
		},
		{
			name: "unreadable response", status: http.StatusOK, question: "hi",
			body: `not json`,
			want: "Claude returned an unreadable response", wantRequests: 1,
		},
		{
			name: "api error message", status: http.StatusBadRequest, question: "hi",
			body: `{"error":{"type":"invalid_request_error","message":"Bad key ` + apiKey + `"}}`,
			want: "Bad key [redacted]", wantRequests: 1, logContainsKey: true,
		},
		{
			name: "api error fallback", status: http.StatusInternalServerError, question: "hi",
			body: "boom",
			want: "Claude answered 500", wantRequests: 1,
		},
		{
			name: "invalid key characters", status: http.StatusOK, question: "hi", apiKey: "bad key",
			body: `{}`,
			want: "Invalid Anthropic API key", wantRequests: 0,
		},
		{
			name: "missing question", status: http.StatusOK, question: "", body: `{}`,
			want: "No question was given to Claude.", wantRequests: 0,
		},
		{
			name: "invalid base url", status: http.StatusOK, question: "hi", baseURL: "ftp://example",
			body: `{}`,
			want: "Invalid Anthropic base URL", wantRequests: 0,
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				requests.Add(1)
				writer.WriteHeader(testCase.status)
				writer.Write([]byte(testCase.body))
			}))
			defer server.Close()
			baseURL := server.URL
			if testCase.baseURL != "" {
				baseURL = testCase.baseURL
			}
			key := apiKey
			if testCase.apiKey != "" {
				key = testCase.apiKey
			}
			setTestClaudeConfig(t, key, baseURL, defaultAnthropicModel)

			originalLogOutput := log.Writer()
			t.Cleanup(func() { log.SetOutput(originalLogOutput) })
			logBuffer := &safeBuffer{}
			log.SetOutput(logBuffer)

			arguments, _ := json.Marshal(map[string]string{"question": testCase.question})
			result, end := executeAskClaudeToolCall(context.Background(), liveFunctionCall{
				Name: "ask_claude",
				Args: arguments,
			})
			if result != testCase.want || end {
				t.Errorf("result: got %q end=%v, want %q", result, end, testCase.want)
			}
			if int(requests.Load()) != testCase.wantRequests {
				t.Errorf("Claude requests: got %d, want %d", requests.Load(), testCase.wantRequests)
			}
			if testCase.logContainsKey {
				logged := string(logBuffer.snapshot())
				if strings.Contains(logged, apiKey) || strings.Contains(result, apiKey) {
					t.Errorf("Claude error leaked the key: result=%q log=%q", result, logged)
				}
				if !strings.Contains(logged, "Claude tool ask_claude failed") {
					t.Errorf("Claude error was not logged: %q", logged)
				}
			}
		})
	}
}

func TestClaudeToolRedactsKeyInSuccessResult(t *testing.T) {
	const apiKey = "claude-success-secret"
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Write([]byte(`{"content":[{"type":"text","text":"The key is ` + apiKey + `."}],"stop_reason":"end_turn"}`))
	}))
	defer server.Close()
	setTestClaudeConfig(t, apiKey, server.URL, "custom-claude-model")

	result, _ := executeAskClaudeToolCall(context.Background(), liveFunctionCall{
		Name: "ask_claude",
		Args: json.RawMessage(`{"question":"tell me"}`),
	})
	if result != "The key is [redacted]." {
		t.Errorf("Claude success result did not redact the key: %q", result)
	}
}

func TestClaudeClientDoesNotFollowRedirects(t *testing.T) {
	const apiKey = "claude-redirect-secret"
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		writer.Write([]byte(`{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`))
	}))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, target.URL+"/v1/messages", http.StatusFound)
	}))
	defer redirect.Close()
	setTestClaudeConfig(t, apiKey, redirect.URL, defaultAnthropicModel)

	result, _ := executeAskClaudeToolCall(context.Background(), liveFunctionCall{
		Name: "ask_claude",
		Args: json.RawMessage(`{"question":"hi"}`),
	})
	if result != "Claude answered 302" {
		t.Errorf("redirect result: got %q, want Claude answered 302", result)
	}
	if targetHits.Load() != 0 {
		t.Errorf("Claude client followed a redirect (%d target hits)", targetHits.Load())
	}
}

func TestCurrentLocalTime(t *testing.T) {
	for _, zone := range []string{"Europe/Athens", "UTC"} {
		t.Run(zone, func(t *testing.T) {
			t.Setenv("TZ", zone)
			location, err := time.LoadLocation(zone)
			if err != nil {
				t.Fatalf("LoadLocation(%q): %v", zone, err)
			}
			before := time.Now().In(location).Format("Monday 2 January 2006, 15:04") + ", " + zone
			result := currentLocalTime()
			after := time.Now().In(location).Format("Monday 2 January 2006, 15:04") + ", " + zone
			if result != before && result != after {
				t.Errorf("currentLocalTime: got %q, want %q or %q", result, before, after)
			}
		})
	}
}

func TestLiveSessionClaudeAndTimeTools(t *testing.T) {
	t.Run("declares and runs time and Claude tools", func(t *testing.T) {
		const apiKey = "live-claude-token"
		claudeServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			if request.Header.Get("x-api-key") != apiKey {
				http.Error(writer, "unauthorized", http.StatusUnauthorized)
				return
			}
			writer.Write([]byte(`{"content":[{"type":"text","text":"Claude says hi."}],"stop_reason":"end_turn"}`))
		}))
		defer claudeServer.Close()
		setTestClaudeConfig(t, apiKey, claudeServer.URL, defaultAnthropicModel)
		setTestSymphonyConfig(t, "", "")

		session, fake, conn, _, setup := startTestLiveSession(t, true, 5*time.Second, 8)
		names := declarationNames(liveSetupDeclarations(t, setup))
		for _, name := range []string{"get_current_time", "ask_claude"} {
			if !names[name] {
				t.Errorf("setup is missing tool %q", name)
			}
		}

		beforeCalls := statusToolCalls.Load()
		writeFakeServerMessage(t, conn, map[string]any{
			"toolCall": map[string]any{
				"functionCalls": []any{map[string]any{
					"id":   "call-time-1",
					"name": "get_current_time",
					"args": map[string]any{},
				}},
			},
		})
		timeMessage := fake.waitClientMessage(t)
		timeResponses := timeMessage["toolResponse"].(map[string]any)["functionResponses"].([]any)
		if len(timeResponses) != 1 {
			t.Fatalf("time tool responses: got %d, want 1", len(timeResponses))
		}
		timeResponse := timeResponses[0].(map[string]any)
		if timeResponse["id"] != "call-time-1" || timeResponse["name"] != "get_current_time" {
			t.Errorf("time tool response: %#v", timeResponse)
		}
		if result := timeResponse["response"].(map[string]any)["result"].(string); result == "" {
			t.Error("time tool returned an empty result")
		}
		if statusToolCalls.Load() != beforeCalls+1 {
			t.Errorf("statusToolCalls after time tool: got %d, want %d", statusToolCalls.Load(), beforeCalls+1)
		}

		writeFakeServerMessage(t, conn, map[string]any{
			"toolCall": map[string]any{
				"functionCalls": []any{map[string]any{
					"id":   "call-claude-1",
					"name": "ask_claude",
					"args": map[string]any{"question": "What is 2 plus 2?"},
				}},
			},
		})
		claudeMessage := fake.waitClientMessage(t)
		claudeResponses := claudeMessage["toolResponse"].(map[string]any)["functionResponses"].([]any)
		if len(claudeResponses) != 1 {
			t.Fatalf("Claude tool responses: got %d, want 1", len(claudeResponses))
		}
		claudeResponse := claudeResponses[0].(map[string]any)
		if claudeResponse["id"] != "call-claude-1" || claudeResponse["name"] != "ask_claude" {
			t.Errorf("Claude tool response: %#v", claudeResponse)
		}
		if result := claudeResponse["response"].(map[string]any)["result"].(string); result != "Claude says hi." {
			t.Errorf("Claude tool result: %q", result)
		}
		if statusToolCalls.Load() != beforeCalls+2 {
			t.Errorf("statusToolCalls after Claude tool: got %d, want %d", statusToolCalls.Load(), beforeCalls+2)
		}
		select {
		case <-session.done():
			t.Fatalf("session ended after Claude tool call: %v", session.err())
		default:
		}
	})

	t.Run("timeout names the Claude tool kind", func(t *testing.T) {
		originalTimeout := liveClaudeToolTimeout
		t.Cleanup(func() { liveClaudeToolTimeout = originalTimeout })
		liveClaudeToolTimeout = 50 * time.Millisecond

		const apiKey = "live-claude-timeout-token"
		requestStarted := make(chan struct{})
		claudeServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			io.Copy(io.Discard, request.Body)
			close(requestStarted)
			<-request.Context().Done()
		}))
		defer claudeServer.Close()
		setTestClaudeConfig(t, apiKey, claudeServer.URL, defaultAnthropicModel)
		setTestSymphonyConfig(t, "", "")

		session, fake, conn, _, _ := startTestLiveSession(t, true, 5*time.Second, 8)
		writeFakeServerMessage(t, conn, map[string]any{
			"toolCall": map[string]any{
				"functionCalls": []any{map[string]any{
					"id":   "call-claude-timeout",
					"name": "ask_claude",
					"args": map[string]any{"question": "slow"},
				}},
			},
		})
		select {
		case <-requestStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("Claude tool request did not start")
		}
		responseMessage := fake.waitClientMessage(t)
		responses := responseMessage["toolResponse"].(map[string]any)["functionResponses"].([]any)
		if len(responses) != 1 {
			t.Fatalf("Claude timeout responses: got %d, want 1", len(responses))
		}
		response := responses[0].(map[string]any)
		if result := response["response"].(map[string]any)["result"].(string); result != "failed: Claude request timed out" {
			t.Errorf("Claude timeout result: got %q, want failed: Claude request timed out", result)
		}
		select {
		case <-session.done():
			t.Fatalf("session ended after Claude tool timeout: %v", session.err())
		default:
		}
	})
}
