package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// chatRequest is the part of a chat completion request a test inspects.
type chatRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`
}

// writeJSONFile writes data to a temporary file in the test's temp directory.
func writeJSONFile(t *testing.T, name string, data string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

// TestLoadBackends verifies that the -backends file is resolved into device-mapped
// backends with environment API keys, and that a missing key or broken reference fails
// startup instead of failing on the first utterance.
func TestLoadBackends(t *testing.T) {
	t.Setenv("HAVPE_TEST_GEMINI_KEY", "gemini-key")
	t.Setenv("HAVPE_TEST_STAVROBOT_KEY", "stav-key")

	path := writeJSONFile(t, "backends.json", `{
		"default": "gemini",
		"devices": {"kitchen": "stavrobot"},
		"backends": {
			"gemini": {
				"base_url": "https://gemini.example/v1/",
				"api_key_env": "HAVPE_TEST_GEMINI_KEY",
				"model": "gemini-model",
				"system_prompt": "Be brief.",
				"tools": true
			},
			"stavrobot": {
				"base_url": "https://stavrobot.example",
				"api_key_env": "HAVPE_TEST_STAVROBOT_KEY",
				"model": "stav-model",
				"tools": false
			}
		}
	}`)
	config, err := loadBackends(path)
	if err != nil {
		t.Fatalf("loadBackends: %v", err)
	}
	if config.Default.Name != "gemini" || config.Default.BaseURL != "https://gemini.example/v1" ||
		config.Default.APIKey != "gemini-key" || config.Default.Model != "gemini-model" ||
		config.Default.SystemPrompt != "Be brief." || !config.Default.Tools {
		t.Errorf("default backend: got %+v", config.Default)
	}
	stavrobot := config.backendForDevice("kitchen")
	if stavrobot == nil || stavrobot.Name != "stavrobot" || stavrobot.APIKey != "stav-key" ||
		stavrobot.Model != "stav-model" || stavrobot.Tools {
		t.Errorf("kitchen backend: got %+v", stavrobot)
	}
	if fallback := config.backendForDevice("bedroom"); fallback.Name != "gemini" {
		t.Errorf("unmapped device backend: got %q, want gemini", fallback.Name)
	}

	t.Run("missing api key env", func(t *testing.T) {
		t.Setenv("HAVPE_TEST_MISSING_KEY", "")
		missingPath := writeJSONFile(t, "missing.json", `{
			"default": "gemini",
			"backends": {
				"gemini": {
					"base_url": "https://gemini.example",
					"api_key_env": "HAVPE_TEST_MISSING_KEY",
					"model": "gemini-model"
				}
			}
		}`)
		if _, err := loadBackends(missingPath); err == nil {
			t.Fatal("expected an error when the api_key_env variable is empty")
		}
	})

	t.Run("unknown device backend", func(t *testing.T) {
		unknownPath := writeJSONFile(t, "unknown.json", `{
			"default": "gemini",
			"devices": {"kitchen": "missing"},
			"backends": {
				"gemini": {
					"base_url": "https://gemini.example",
					"api_key_env": "HAVPE_TEST_GEMINI_KEY",
					"model": "gemini-model"
				}
			}
		}`)
		if _, err := loadBackends(unknownPath); err == nil {
			t.Fatal("expected an error when a device references an unknown backend")
		}
	})

	t.Run("invalid JSON", func(t *testing.T) {
		invalidPath := writeJSONFile(t, "invalid.json", `{`)
		if _, err := loadBackends(invalidPath); err == nil {
			t.Fatal("expected an error for invalid JSON")
		}
	})

	t.Run("system prompt files", func(t *testing.T) {
		directory := t.TempDir()
		relativePrompt := "Relative prompt.\n"
		absolutePrompt := "Absolute prompt.\n"
		if err := os.WriteFile(filepath.Join(directory, "relative.txt"), []byte(relativePrompt), 0o644); err != nil {
			t.Fatalf("write relative prompt: %v", err)
		}
		absolutePath := filepath.Join(directory, "absolute.txt")
		if err := os.WriteFile(absolutePath, []byte(absolutePrompt), 0o644); err != nil {
			t.Fatalf("write absolute prompt: %v", err)
		}
		path := filepath.Join(directory, "backends.json")
		content := `{
			"default": "chat",
			"devices": {"kitchen": "live"},
			"backends": {
				"chat": {
					"base_url": "https://chat.example",
					"api_key_env": "HAVPE_TEST_GEMINI_KEY",
					"model": "chat-model",
					"system_prompt_file": "relative.txt"
				},
				"live": {
					"live": true,
					"api_key_env": "HAVPE_TEST_GEMINI_KEY",
					"model": "live-model",
					"system_prompt_file": "` + absolutePath + `"
				}
			}
		}`
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatalf("write backends: %v", err)
		}
		config, err := loadBackends(path)
		if err != nil {
			t.Fatalf("loadBackends: %v", err)
		}
		if config.Default.SystemPrompt != relativePrompt {
			t.Errorf("chat system prompt: got %q, want %q", config.Default.SystemPrompt, relativePrompt)
		}
		live := config.backendForDevice("kitchen")
		if live == nil || live.SystemPrompt != absolutePrompt {
			t.Errorf("live system prompt: got %+v, want %q", live, absolutePrompt)
		}
	})

	t.Run("system prompt file conflicts with inline prompt", func(t *testing.T) {
		conflictPath := writeJSONFile(t, "conflict.json", `{
			"default": "gemini",
			"backends": {
				"gemini": {
					"base_url": "https://gemini.example",
					"api_key_env": "HAVPE_TEST_GEMINI_KEY",
					"model": "gemini-model",
					"system_prompt": "Be brief.",
					"system_prompt_file": "prompt.txt"
				}
			}
		}`)
		promptPath := filepath.Join(filepath.Dir(conflictPath), "prompt.txt")
		if err := os.WriteFile(promptPath, []byte("From file."), 0o644); err != nil {
			t.Fatalf("write prompt: %v", err)
		}
		_, err := loadBackends(conflictPath)
		if err == nil {
			t.Fatal("expected an error when both system_prompt and system_prompt_file are set")
		}
		if !strings.Contains(err.Error(), `backend "gemini": set at most one of system_prompt and system_prompt_file`) {
			t.Fatalf("conflict error: got %q", err)
		}
	})

	t.Run("missing system prompt file", func(t *testing.T) {
		missingPath := writeJSONFile(t, "missing-prompt.json", `{
			"default": "gemini",
			"backends": {
				"gemini": {
					"base_url": "https://gemini.example",
					"api_key_env": "HAVPE_TEST_GEMINI_KEY",
					"model": "gemini-model",
					"system_prompt_file": "does-not-exist.txt"
				}
			}
		}`)
		if _, err := loadBackends(missingPath); err == nil {
			t.Fatal("expected an error for an unreadable system_prompt_file")
		}
	})
}

// TestChatBackendSelectionPerDevice verifies that each device calls the backend it is
// mapped to, with that backend's endpoint, bearer key and model.
func TestChatBackendSelectionPerDevice(t *testing.T) {
	type captured struct {
		path          string
		authorization string
		request       chatRequest
	}
	startServer := func(reply string, responses chan<- captured) *httptest.Server {
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			var body chatRequest
			if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
				http.Error(writer, "invalid JSON", http.StatusBadRequest)
				return
			}
			responses <- captured{
				path:          request.URL.Path,
				authorization: request.Header.Get("Authorization"),
				request:       body,
			}
			writer.Header().Set("Content-Type", "application/json")
			json.NewEncoder(writer).Encode(map[string]any{
				"choices": []any{map[string]any{"message": map[string]any{"content": reply}}},
			})
		}))
		t.Cleanup(server.Close)
		return server
	}

	responsesA := make(chan captured, 1)
	responsesB := make(chan captured, 1)
	serverA := startServer("reply-a", responsesA)
	serverB := startServer("reply-b", responsesB)

	config := &backendsConfig{
		Default: &chatBackend{
			Name:    "a",
			BaseURL: serverA.URL,
			APIKey:  "key-a",
			Model:   "model-a",
		},
		Devices: map[string]*chatBackend{
			"office": {
				Name:    "b",
				BaseURL: serverB.URL,
				APIKey:  "key-b",
				Model:   "model-b",
			},
		},
	}

	kitchen := &connectionState{deviceName: "kitchen", backend: config.backendForDevice("kitchen")}
	reply, _, err := kitchen.requestReply("hello from kitchen")
	if err != nil {
		t.Fatalf("kitchen requestReply: %v", err)
	}
	if reply != "reply-a" {
		t.Errorf("kitchen reply: got %q, want reply-a", reply)
	}
	gotA := <-responsesA
	if gotA.path != "/chat/completions" || gotA.authorization != "Bearer key-a" || gotA.request.Model != "model-a" {
		t.Errorf("kitchen backend request: got %+v", gotA)
	}
	select {
	case gotB := <-responsesB:
		t.Errorf("office backend was called for the kitchen device: %+v", gotB)
	default:
	}

	office := &connectionState{deviceName: "office", backend: config.backendForDevice("office")}
	reply, _, err = office.requestReply("hello from office")
	if err != nil {
		t.Fatalf("office requestReply: %v", err)
	}
	if reply != "reply-b" {
		t.Errorf("office reply: got %q, want reply-b", reply)
	}
	gotB := <-responsesB
	if gotB.path != "/chat/completions" || gotB.authorization != "Bearer key-b" || gotB.request.Model != "model-b" {
		t.Errorf("office backend request: got %+v", gotB)
	}
}

// TestChatHistoryFollowUpAndReset verifies that conversation history is shared across
// separate wake words within the timeout, including after non-question replies, and is
// dropped once the last turn is older than the timeout.
func TestChatHistoryFollowUpAndReset(t *testing.T) {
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
	defer ttsServer.Close()
	sonioxAPIKey = "key"
	sonioxVoice = "Sebastian"
	sonioxTTSEndpoint = ttsServer.URL

	replies := []string{"Are you sure?", "It is done.", "Hello.", "Fresh."}
	replyQueue := make(chan string, len(replies))
	for _, reply := range replies {
		replyQueue <- reply
	}
	requests := make(chan chatRequest, len(replies))
	chatServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var body chatRequest
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			http.Error(writer, "invalid JSON", http.StatusBadRequest)
			return
		}
		requests <- body
		reply := <-replyQueue
		writer.Header().Set("Content-Type", "application/json")
		json.NewEncoder(writer).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": reply}}},
		})
	}))
	defer chatServer.Close()

	connection := &connectionState{
		deviceName: "kitchen",
		backend: &chatBackend{
			Name:         "test",
			BaseURL:      chatServer.URL,
			APIKey:       "key",
			Model:        "test-model",
			SystemPrompt: "Be brief.",
		},
	}
	runTurn := func(transcript string) chatRequest {
		t.Helper()
		pipeline := &pipelineState{transcriptChannel: make(chan string, 1)}
		pipeline.transcriptChannel <- transcript
		written := &bytes.Buffer{}
		if err := runPipelineResponse(written, pipeline, connection, "http://tone", "http://error", "http://reply"); err != nil {
			t.Fatalf("runPipelineResponse(%q): %v", transcript, err)
		}
		if stream := takePendingTTSStream("kitchen"); stream != nil {
			stream.Close()
		}
		select {
		case request := <-requests:
			return request
		default:
			t.Fatalf("backend received no request for %q", transcript)
			return chatRequest{}
		}
	}

	first := runTurn("is it ready")
	wantFirst := []chatMessage{
		{Role: "system", Content: "Be brief."},
		{Role: "user", Content: "is it ready"},
	}
	if !reflect.DeepEqual(first.Messages, wantFirst) {
		t.Errorf("first request messages: got %v, want %v", first.Messages, wantFirst)
	}

	second := runTurn("yes")
	wantSecond := []chatMessage{
		{Role: "system", Content: "Be brief."},
		{Role: "user", Content: "is it ready"},
		{Role: "assistant", Content: "Are you sure?"},
		{Role: "user", Content: "yes"},
	}
	if !reflect.DeepEqual(second.Messages, wantSecond) {
		t.Errorf("follow-up request messages: got %v, want %v", second.Messages, wantSecond)
	}

	// Two minutes after the last turn still shares the conversation.
	connection.historyUpdatedAt = time.Now().Add(-2 * time.Minute)
	third := runTurn("two minutes later")
	wantThird := []chatMessage{
		{Role: "system", Content: "Be brief."},
		{Role: "user", Content: "is it ready"},
		{Role: "assistant", Content: "Are you sure?"},
		{Role: "user", Content: "yes"},
		{Role: "assistant", Content: "It is done."},
		{Role: "user", Content: "two minutes later"},
	}
	if !reflect.DeepEqual(third.Messages, wantThird) {
		t.Errorf("within-timeout request messages: got %v, want %v", third.Messages, wantThird)
	}

	// Six minutes after the last turn starts a fresh conversation.
	connection.historyUpdatedAt = time.Now().Add(-(conversationHistoryTimeout + time.Minute))
	fourth := runTurn("after a long break")
	wantFourth := []chatMessage{
		{Role: "system", Content: "Be brief."},
		{Role: "user", Content: "after a long break"},
	}
	if !reflect.DeepEqual(fourth.Messages, wantFourth) {
		t.Errorf("expired-history request messages: got %v, want %v", fourth.Messages, wantFourth)
	}
}

// TestChatBackendErrors verifies that a non-200 status and an empty choices array are
// reported as errors, so the device gets the error sound rather than a silent reply.
func TestChatBackendErrors(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{name: "non-200 status", status: http.StatusInternalServerError, body: `{}`},
		{name: "empty choices", status: http.StatusOK, body: `{"choices":[]}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
				writer.WriteHeader(test.status)
				writer.Write([]byte(test.body))
			}))
			defer server.Close()
			connection := &connectionState{
				deviceName: "kitchen",
				backend: &chatBackend{
					Name:    "test",
					BaseURL: server.URL,
					APIKey:  "key",
					Model:   "test-model",
				},
			}
			if _, _, err := connection.requestReply("hello"); err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}
