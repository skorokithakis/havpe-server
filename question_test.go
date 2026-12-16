package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"havpe-server/api"

	"google.golang.org/protobuf/proto"
)

// TestIsQuestion covers the replies that should and should not keep the conversation
// going: each accepted question mark, the trailing characters ignored in front of the
// decision, and the endings that are ordinary statements or other punctuation.
func TestIsQuestion(t *testing.T) {
	tests := []struct {
		name string
		text string
		want bool
	}{
		{"ASCII question mark", "What time is it?", true},
		{"full-width question mark", "几点了？", true},
		{"ASCII semicolon, as Greek uses for a question", "τι ώρα είναι;", true},
		{"U+037E question mark", "τι ώρα είναι;", true},
		{"trailing whitespace", "What time is it?\n", true},
		{"closing double quote", `He said "Is it raining?"`, true},
		{"closing single quote", "Is it raining?'", true},
		{"closing brackets", "(Are you sure?)]", true},
		{"right and left pointing quotes", "«Are you sure?»", true},
		{"curly closing quotes", "Are you sure?”’", true},
		{"statement", "It is three o'clock.", false},
		{"exclamation mark", "Watch out!", false},
		{"colon", "The answer is:", false},
		{"ellipsis", "Well...", false},
		{"full stop after a question mark", "Is it raining? I thought so.", false},
		{"closing punctuation on a statement", `He said "It is three o'clock."`, false},
		{"full-width closing brackets", "（几点了？）", true},
		{"only whitespace and closing punctuation", `  "?!" `, false},
		{"empty reply", "", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := isQuestion(test.text); got != test.want {
				t.Errorf("isQuestion(%q): got %t, want %t", test.text, got, test.want)
			}
		})
	}
}

// sentEvents decodes every VoiceAssistantEventResponse frame the pipeline wrote to
// written, in order.
func sentEvents(t *testing.T, written *bytes.Buffer) []*api.VoiceAssistantEventResponse {
	t.Helper()
	reader := bufio.NewReader(bytes.NewReader(written.Bytes()))
	var events []*api.VoiceAssistantEventResponse
	for {
		messageType, data, err := ReadFrame(reader)
		if err != nil {
			// ReadFrame wraps the end of the stream in its own error.
			if errors.Is(err, io.EOF) {
				return events
			}
			t.Fatalf("ReadFrame: %v", err)
		}
		if messageType != messageTypeVoiceAssistantEventResponse {
			continue
		}
		event := &api.VoiceAssistantEventResponse{}
		if err := proto.Unmarshal(data, event); err != nil {
			t.Fatalf("unmarshal VoiceAssistantEventResponse: %v", err)
		}
		events = append(events, event)
	}
}

// TestRunPipelineResponse_setsContinueConversation verifies that a run ending in a
// spoken reply always tells the device explicitly whether to continue the conversation:
// a question that was synthesized keeps it going, while a statement, or a question whose
// synthesis failed so that the tone plays instead, ends it.
func TestRunPipelineResponse_setsContinueConversation(t *testing.T) {
	originalAPIKey, originalVoice, originalEndpoint := sonioxAPIKey, sonioxVoice, sonioxTTSEndpoint
	t.Cleanup(func() {
		sonioxAPIKey, sonioxVoice, sonioxTTSEndpoint = originalAPIKey, originalVoice, originalEndpoint
		if stream := takePendingTTSStream("kitchen"); stream != nil {
			stream.Close()
		}
	})

	// reply and ttsStatus are read by the stubs between calls, after the test has set
	// them for the case under run.
	var reply string
	var ttsStatus int
	chatServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		body, err := json.Marshal(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"content": reply}}},
		})
		if err != nil {
			http.Error(writer, "marshal reply", http.StatusInternalServerError)
			return
		}
		writer.Write(body)
	}))
	defer chatServer.Close()

	ttsServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(ttsStatus)
	}))
	defer ttsServer.Close()
	sonioxAPIKey = "key"
	sonioxVoice = "Sebastian"
	sonioxTTSEndpoint = ttsServer.URL

	tests := []struct {
		name      string
		reply     string
		ttsStatus int
		wantValue string
	}{
		{name: "statement", reply: "It is three o'clock.", ttsStatus: http.StatusOK, wantValue: "0"},
		{name: "question", reply: "What time is it?", ttsStatus: http.StatusOK, wantValue: "1"},
		{name: "question whose synthesis fails", reply: "What time is it?", ttsStatus: http.StatusInternalServerError, wantValue: "0"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			reply = test.reply
			ttsStatus = test.ttsStatus
			pipeline := &pipelineState{transcriptChannel: make(chan string, 1)}
			pipeline.transcriptChannel <- "what time is it"
			written := &bytes.Buffer{}
			connection := &connectionState{
				deviceName: "kitchen",
				backend: &chatBackend{
					Name:    "test",
					BaseURL: chatServer.URL,
					APIKey:  "key",
					Model:   "test-model",
				},
			}

			if err := runPipelineResponse(written, pipeline, connection, "http://tone", "http://error", "http://reply"); err != nil {
				t.Fatalf("runPipelineResponse: %v", err)
			}

			intentEnds := 0
			for _, event := range sentEvents(t, written) {
				if event.GetEventType() != api.VoiceAssistantEvent_VOICE_ASSISTANT_INTENT_END {
					continue
				}
				intentEnds++
				if got := event.GetData(); len(got) != 1 || got[0].GetName() != "continue_conversation" || got[0].GetValue() != test.wantValue {
					t.Errorf("INTENT_END data: got %v, want continue_conversation=%q", got, test.wantValue)
				}
			}
			if intentEnds != 1 {
				t.Errorf("got %d INTENT_END events, want 1", intentEnds)
			}
		})
	}
}
