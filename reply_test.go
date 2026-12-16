package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
// via reply_and_listen, while tools=false backends keep the ends-with-'?' rule.
func TestRunPipelineResponse_followUpDecision(t *testing.T) {
	setupReplyTTS(t)

	plainQuestion := map[string]any{"role": "assistant", "content": "What time is it?"}
	replyAndListen := map[string]any{
		"role": "assistant",
		"tool_calls": []any{map[string]any{
			"id":   "call_1",
			"type": "function",
			"function": map[string]any{
				"name":      "reply_and_listen",
				"arguments": `{"text":"What time is it?"}`,
			},
		}},
	}
	tests := []struct {
		name         string
		tools        bool
		message      map[string]any
		wantContinue string
		wantSpoken   string
		wantHistory  int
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
			name:         "tools backend reply_and_listen continues",
			tools:        true,
			message:      replyAndListen,
			wantContinue: "1",
			wantSpoken:   "What time is it?",
			wantHistory:  3,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var calls atomic.Int32
			chatServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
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
			if got := intentEndValue(t, written); got != test.wantContinue {
				t.Errorf("continue_conversation: got %q, want %q", got, test.wantContinue)
			}
			if got := spokenReply(t, written); got != test.wantSpoken {
				t.Errorf("spoken reply: got %q, want %q", got, test.wantSpoken)
			}
			if len(connection.history) != test.wantHistory {
				t.Errorf("history length: got %d, want %d: %v", len(connection.history), test.wantHistory, connection.history)
			}
			if test.tools && len(connection.history) == 3 {
				last := connection.history[2]
				if last.Role != "tool" || last.ToolCallID != "call_1" || last.Content != "listening" {
					t.Errorf("reply_and_listen tool result: got %+v", last)
				}
			}
			if stream := takePendingTTSStream("kitchen"); stream != nil {
				stream.Close()
			}
		})
	}
}

// TestRequestReply_invalidReplyAndListen verifies that empty text and multiple
// reply_and_listen calls become failed tool results and the tool loop continues.
func TestRequestReply_invalidReplyAndListen(t *testing.T) {
	emptyText := []any{map[string]any{
		"id":   "call_1",
		"type": "function",
		"function": map[string]any{
			"name":      "reply_and_listen",
			"arguments": `{"text":"   "}`,
		},
	}}
	multipleCalls := []any{
		map[string]any{
			"id":   "call_1",
			"type": "function",
			"function": map[string]any{
				"name":      "reply_and_listen",
				"arguments": `{"text":"First?"}`,
			},
		},
		map[string]any{
			"id":   "call_2",
			"type": "function",
			"function": map[string]any{
				"name":      "reply_and_listen",
				"arguments": `{"text":"Second?"}`,
			},
		},
	}
	tests := []struct {
		name       string
		toolCalls  []any
		wantFailed int
	}{
		{name: "empty text", toolCalls: emptyText, wantFailed: 1},
		{name: "multiple calls", toolCalls: multipleCalls, wantFailed: 2},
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
				t.Errorf("model calls: got %d, want 2", got)
			}
			<-requests
			second := <-requests
			failed := 0
			for _, message := range second.Messages {
				if message.Role == "tool" && strings.HasPrefix(message.Content, "failed:") {
					failed++
				}
			}
			if failed != test.wantFailed {
				t.Errorf("failed tool results in second request: got %d, want %d: %v",
					failed, test.wantFailed, second.Messages)
			}
		})
	}
}

// TestEnabledToolDefinitions_includesReplyAndListen verifies that reply_and_listen is
// offered even when -shortcuts is not set.
func TestEnabledToolDefinitions_includesReplyAndListen(t *testing.T) {
	originalPath := shortcutsFilePath
	t.Cleanup(func() { shortcutsFilePath = originalPath })
	shortcutsFilePath = ""

	for _, definition := range enabledToolDefinitions() {
		if definition.Function.Name == "reply_and_listen" {
			return
		}
	}
	t.Fatal("reply_and_listen is not offered when tools are enabled")
}
