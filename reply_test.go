package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"havpe-server/api"
)

func setupReplyTTS(t *testing.T) {
	t.Helper()
	originalAPIKey, originalVoice, originalEndpoint := sonioxAPIKey, sonioxVoice, sonioxTTSEndpoint
	t.Cleanup(func() {
		sonioxAPIKey, sonioxVoice, sonioxTTSEndpoint = originalAPIKey, originalVoice, originalEndpoint
		if stream := takePendingTTSStream("kitchen"); stream != nil {
			stream.Close()
		}
	})

	ttsServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Write([]byte("mp3"))
	}))
	t.Cleanup(ttsServer.Close)
	sonioxAPIKey = "key"
	sonioxVoice = "Sebastian"
	sonioxTTSEndpoint = ttsServer.URL
}

func intentEndValue(t *testing.T, written *bytes.Buffer) string {
	t.Helper()
	value := ""
	found := false
	for _, event := range sentEvents(t, written) {
		if event.GetEventType() != api.VoiceAssistantEvent_VOICE_ASSISTANT_INTENT_END {
			continue
		}
		found = true
		for _, data := range event.GetData() {
			if data.GetName() == "continue_conversation" {
				value = data.GetValue()
			}
		}
	}
	if !found {
		t.Fatal("no INTENT_END event was sent")
	}
	return value
}

func spokenReply(t *testing.T, written *bytes.Buffer) string {
	t.Helper()
	text := ""
	for _, event := range sentEvents(t, written) {
		if event.GetEventType() != api.VoiceAssistantEvent_VOICE_ASSISTANT_TTS_START {
			continue
		}
		for _, data := range event.GetData() {
			if data.GetName() == "text" {
				text = data.GetValue()
			}
		}
	}
	return text
}

// TestRunPipelineResponse_followUpDecision verifies that tools backends continue only
// via a reply call with wait_for_answer true, while tools=false backends keep the
// ends-with-'?' rule. It also verifies that no request sends tool_choice, which Anthropic models
// with extended thinking reject when it forces a tool call.
func TestRunPipelineResponse_followUpDecision(t *testing.T) {
	setupReplyTTS(t)

	plainQuestion := map[string]any{"role": "assistant", "content": "What time is it?"}
	replyMessage := func(text string, waitForAnswer bool) map[string]any {
		return map[string]any{
			"role": "assistant",
			"tool_calls": []any{map[string]any{
				"id":   "call_1",
				"type": "function",
				"function": map[string]any{
					"name":      "reply",
					"arguments": `{"text":"` + text + `","wait_for_answer":` + strconv.FormatBool(waitForAnswer) + `}`,
				},
			}},
		}
	}
	tests := []struct {
		name           string
		tools          bool
		message        map[string]any
		wantContinue   string
		wantSpoken     string
		wantHistory    int
		wantToolResult string
	}{
		{
			name:         "tools backend plain question does not continue",
			tools:        true,
			message:      plainQuestion,
			wantContinue: "0",
			wantSpoken:   "What time is it?",
			wantHistory:  2,
		},
		{
			name:         "tools=false backend question continues",
			tools:        false,
			message:      plainQuestion,
			wantContinue: "1",
			wantSpoken:   "What time is it?",
			wantHistory:  2,
		},
		{
			name:           "tools backend reply with wait_for_answer true continues for non-question",
			tools:          true,
			message:        replyMessage("It is three.", true),
			wantContinue:   "1",
			wantSpoken:     "It is three.",
			wantHistory:    3,
			wantToolResult: "replied",
		},
		{
			name:           "tools backend reply with wait_for_answer false does not continue for question",
			tools:          true,
			message:        replyMessage("What time is it?", false),
			wantContinue:   "0",
			wantSpoken:     "What time is it?",
			wantHistory:    3,
			wantToolResult: "replied",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			requests := make(chan struct {
				Tools      []chatToolDefinition `json:"tools"`
				ToolChoice *string              `json:"tool_choice"`
			}, 1)
			chatServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				calls.Add(1)
				var body struct {
					Tools      []chatToolDefinition `json:"tools"`
					ToolChoice *string              `json:"tool_choice"`
				}
				if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
					http.Error(writer, "invalid JSON", http.StatusBadRequest)
					return
				}
				requests <- body
				writer.Header().Set("Content-Type", "application/json")
				json.NewEncoder(writer).Encode(map[string]any{
					"choices": []any{map[string]any{"message": test.message}},
				})
			}))
			defer chatServer.Close()

			connection := &connectionState{
				deviceName: "kitchen",
				backend: &chatBackend{
					Name:    "test",
					BaseURL: chatServer.URL,
					APIKey:  "key",
					Model:   "test-model",
					Tools:   test.tools,
				},
			}
			pipeline := &pipelineState{transcriptChannel: make(chan string, 1)}
			pipeline.transcriptChannel <- "what time is it"
			written := &bytes.Buffer{}
			if err := runPipelineResponse(written, pipeline, connection, "http://tone", "http://error", "http://reply"); err != nil {
				t.Fatalf("runPipelineResponse: %v", err)
			}
			if got := calls.Load(); got != 1 {
				t.Errorf("model calls: got %d, want 1", got)
			}
			chatRequest := <-requests
			if test.tools {
				if chatRequest.ToolChoice != nil {
					t.Errorf("tool_choice: got %v, want none", *chatRequest.ToolChoice)
				}
				if len(chatRequest.Tools) != len(enabledToolDefinitions()) {
					t.Errorf("tools offered: got %d, want %d", len(chatRequest.Tools), len(enabledToolDefinitions()))
				}
			} else if chatRequest.ToolChoice != nil || len(chatRequest.Tools) != 0 {
				t.Errorf("tools=false request: got tools=%d tool_choice=%v, want neither", len(chatRequest.Tools), chatRequest.ToolChoice)
			}
			if got := intentEndValue(t, written); got != test.wantContinue {
				t.Errorf("continue_conversation: got %q, want %q", got, test.wantContinue)
			}
			if got := spokenReply(t, written); got != test.wantSpoken {
				t.Errorf("spoken reply: got %q, want %q", got, test.wantSpoken)
			}
			if len(connection.history) != test.wantHistory {
				t.Errorf("history length: got %d, want %d: %v", len(connection.history), test.wantHistory, connection.history)
			}
			if test.wantToolResult != "" {
				last := connection.history[len(connection.history)-1]
				if last.Role != "tool" || last.ToolCallID != "call_1" || last.Content != test.wantToolResult {
					t.Errorf("reply tool result: got %+v", last)
				}
			}
			if stream := takePendingTTSStream("kitchen"); stream != nil {
				stream.Close()
			}
		})
	}
}

// TestRequestReply_invalidReply verifies that empty text, missing wait_for_answer and
// multiple reply calls become failed tool results and the tool loop continues.
func TestRequestReply_invalidReply(t *testing.T) {
	emptyText := []any{map[string]any{
		"id":   "call_1",
		"type": "function",
		"function": map[string]any{
			"name":      "reply",
			"arguments": `{"text":"   ","wait_for_answer":true}`,
		},
	}}
	missingWaitForAnswer := []any{map[string]any{
		"id":   "call_1",
		"type": "function",
		"function": map[string]any{
			"name":      "reply",
			"arguments": `{"text":"Hello?"}`,
		},
	}}
	multipleCalls := []any{
		map[string]any{
			"id":   "call_1",
			"type": "function",
			"function": map[string]any{
				"name":      "reply",
				"arguments": `{"text":"First?","wait_for_answer":true}`,
			},
		},
		map[string]any{
			"id":   "call_2",
			"type": "function",
			"function": map[string]any{
				"name":      "reply",
				"arguments": `{"text":"Second?","wait_for_answer":false}`,
			},
		},
	}
	tests := []struct {
		name              string
		toolCalls         []any
		wantFailedCallIDs []string
	}{
		{name: "empty text", toolCalls: emptyText, wantFailedCallIDs: []string{"call_1"}},
		{name: "missing wait_for_answer", toolCalls: missingWaitForAnswer, wantFailedCallIDs: []string{"call_1"}},
		{name: "multiple calls", toolCalls: multipleCalls, wantFailedCallIDs: []string{"call_1", "call_2"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			requests := make(chan struct {
				Messages []chatMessage `json:"messages"`
			}, 2)
			var calls atomic.Int32
			chatServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				var body struct {
					Messages []chatMessage `json:"messages"`
				}
				if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
					http.Error(writer, "invalid JSON", http.StatusBadRequest)
					return
				}
				requests <- body
				writer.Header().Set("Content-Type", "application/json")
				if calls.Add(1) == 1 {
					json.NewEncoder(writer).Encode(map[string]any{
						"choices": []any{map[string]any{
							"message": map[string]any{
								"role":       "assistant",
								"tool_calls": test.toolCalls,
							},
						}},
					})
					return
				}
				json.NewEncoder(writer).Encode(map[string]any{
					"choices": []any{map[string]any{
						"message": map[string]any{"role": "assistant", "content": "Done."},
					}},
				})
			}))
			defer chatServer.Close()

			connection := &connectionState{
				deviceName: "kitchen",
				backend: &chatBackend{
					Name:    "test",
					BaseURL: chatServer.URL,
					APIKey:  "key",
					Model:   "test-model",
					Tools:   true,
				},
			}
			reply, listen, err := connection.requestReply("hello")
			if err != nil {
				t.Fatalf("requestReply: %v", err)
			}
			if reply != "Done." || listen {
				t.Errorf("reply: got (%q, %t), want (Done., false)", reply, listen)
			}
			if got := calls.Load(); got != 2 {
				t.Fatalf("model calls: got %d, want 2", got)
			}
			<-requests
			second := <-requests
			failedByID := map[string]string{}
			for _, message := range second.Messages {
				if message.Role == "tool" && strings.HasPrefix(message.Content, "failed:") {
					failedByID[message.ToolCallID] = message.Content
				}
			}
			for _, callID := range test.wantFailedCallIDs {
				if _, ok := failedByID[callID]; !ok {
					t.Errorf("no failed tool result for %s: %v", callID, second.Messages)
				}
			}
		})
	}
}

// TestRequestReply_replyWithOtherToolCalls verifies that a valid reply ends the turn
// only after the other tool calls in the same response have run.
func TestRequestReply_replyWithOtherToolCalls(t *testing.T) {
	loadTestCatalogue(t)
	originalHomeURL := homeCommandURL
	t.Cleanup(func() { homeCommandURL = originalHomeURL })

	var homeCommands atomic.Int32
	homeServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		homeCommands.Add(1)
		writer.WriteHeader(http.StatusOK)
	}))
	defer homeServer.Close()
	homeCommandURL = homeServer.URL

	chatServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		json.NewEncoder(writer).Encode(map[string]any{
			"choices": []any{map[string]any{
				"message": map[string]any{
					"role": "assistant",
					"tool_calls": []any{
						map[string]any{
							"id":   "call_1",
							"type": "function",
							"function": map[string]any{
								"name":      "reply",
								"arguments": `{"text":"Lights off.","wait_for_answer":true}`,
							},
						},
						map[string]any{
							"id":   "call_2",
							"type": "function",
							"function": map[string]any{
								"name":      "set_lights",
								"arguments": `{"room":"kitchen","state":"off"}`,
							},
						},
					},
				},
			}},
		})
	}))
	defer chatServer.Close()

	connection := &connectionState{
		deviceName: "kitchen",
		backend: &chatBackend{
			Name:    "test",
			BaseURL: chatServer.URL,
			APIKey:  "key",
			Model:   "test-model",
			Tools:   true,
		},
	}
	reply, listen, err := connection.requestReply("turn off the kitchen lights")
	if err != nil {
		t.Fatalf("requestReply: %v", err)
	}
	if reply != "Lights off." || !listen {
		t.Errorf("reply: got (%q, %t), want (Lights off., true)", reply, listen)
	}
	if got := homeCommands.Load(); got != 1 {
		t.Errorf("home commands sent: got %d, want 1", got)
	}
}

// TestRequestReply_lastCallReplyRunsOtherTools verifies that a valid reply on the last
// allowed model call finishes the request after running its other tool calls.
func TestRequestReply_lastCallReplyRunsOtherTools(t *testing.T) {
	loadTestCatalogue(t)
	originalHomeURL := homeCommandURL
	t.Cleanup(func() { homeCommandURL = originalHomeURL })

	var homeCommands atomic.Int32
	homeServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		homeCommands.Add(1)
		writer.WriteHeader(http.StatusOK)
	}))
	defer homeServer.Close()
	homeCommandURL = homeServer.URL

	requests := make(chan struct {
		Messages []chatMessage `json:"messages"`
	}, maxChatModelCalls+2)
	var calls atomic.Int32
	chatServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var body struct {
			Messages []chatMessage `json:"messages"`
		}
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			http.Error(writer, "invalid JSON", http.StatusBadRequest)
			return
		}
		requests <- body
		writer.Header().Set("Content-Type", "application/json")
		callNumber := calls.Add(1)
		if callNumber > maxChatModelCalls {
			json.NewEncoder(writer).Encode(map[string]any{
				"choices": []any{map[string]any{
					"message": map[string]any{"role": "assistant", "content": "Next."},
				}},
			})
			return
		}
		toolCalls := []any{map[string]any{
			"id":   fmt.Sprintf("call_%d_automation", callNumber),
			"type": "function",
			"function": map[string]any{
				"name":      "set_automation",
				"arguments": `{"room":"all","state":"on"}`,
			},
		}}
		if callNumber == maxChatModelCalls {
			toolCalls = append(toolCalls, map[string]any{
				"id":   fmt.Sprintf("call_%d_reply", callNumber),
				"type": "function",
				"function": map[string]any{
					"name":      "reply",
					"arguments": `{"text":"Done.","wait_for_answer":true}`,
				},
			})
		}
		json.NewEncoder(writer).Encode(map[string]any{
			"choices": []any{map[string]any{
				"message": map[string]any{
					"role":       "assistant",
					"tool_calls": toolCalls,
				},
			}},
		})
	}))
	defer chatServer.Close()

	connection := &connectionState{
		deviceName: "kitchen",
		backend: &chatBackend{
			Name:    "test",
			BaseURL: chatServer.URL,
			APIKey:  "key",
			Model:   "test-model",
			Tools:   true,
		},
	}
	reply, listen, err := connection.requestReply("turn automation on")
	if err != nil {
		t.Fatalf("requestReply: %v", err)
	}
	if reply != "Done." || !listen {
		t.Errorf("reply: got (%q, %t), want (Done., true)", reply, listen)
	}
	if got := calls.Load(); got != maxChatModelCalls {
		t.Fatalf("model calls: got %d, want %d", got, maxChatModelCalls)
	}
	if got := homeCommands.Load(); got != maxChatModelCalls {
		t.Errorf("home commands sent: got %d, want %d", got, maxChatModelCalls)
	}

	if _, _, err := connection.requestReply("next question"); err != nil {
		t.Fatalf("second requestReply: %v", err)
	}
	for index := 0; index < maxChatModelCalls; index++ {
		<-requests
	}
	nextTurn := <-requests
	callIDs := []string{}
	resultCounts := map[string]int{}
	resultContents := map[string]string{}
	for _, message := range nextTurn.Messages {
		if len(message.ToolCalls) > 0 {
			for _, toolCall := range message.ToolCalls {
				callIDs = append(callIDs, toolCall.ID)
			}
		}
		if message.Role != "tool" {
			continue
		}
		resultCounts[message.ToolCallID]++
		resultContents[message.ToolCallID] = message.Content
	}
	if len(callIDs) != maxChatModelCalls+1 {
		t.Errorf("history tool calls: got %d, want %d", len(callIDs), maxChatModelCalls+1)
	}
	for _, callID := range callIDs {
		if got := resultCounts[callID]; got != 1 {
			t.Errorf("history results for %s: got %d, want 1", callID, got)
		}
	}
	finalAutomationID := fmt.Sprintf("call_%d_automation", maxChatModelCalls)
	finalReplyID := fmt.Sprintf("call_%d_reply", maxChatModelCalls)
	if got := resultContents[finalAutomationID]; !strings.HasPrefix(got, "command sent: automation on") {
		t.Errorf("next turn result for %s: got %q, want command sent", finalAutomationID, got)
	}
	if got := resultContents[finalReplyID]; got != "replied" {
		t.Errorf("next turn result for %s: got %q, want replied", finalReplyID, got)
	}
}

// TestEnabledToolDefinitions_includesReply verifies that reply is offered even when
// -shortcuts is not set and requires both arguments.
func TestEnabledToolDefinitions_includesReply(t *testing.T) {
	originalPath := shortcutsFilePath
	t.Cleanup(func() { shortcutsFilePath = originalPath })
	shortcutsFilePath = ""

	for _, definition := range enabledToolDefinitions() {
		if definition.Function.Name != "reply" {
			continue
		}
		if len(definition.Function.Parameters.Required) != 2 ||
			definition.Function.Parameters.Required[0] != "text" ||
			definition.Function.Parameters.Required[1] != "wait_for_answer" {
			t.Errorf("reply required arguments: got %v, want [text wait_for_answer]", definition.Function.Parameters.Required)
		}
		return
	}
	t.Fatal("reply is not offered when tools are enabled")
}
