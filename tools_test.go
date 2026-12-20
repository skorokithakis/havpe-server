package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"havpe-server/api"
)

// TestHomeToolCommand verifies the exact brain2 gweet command strings for every tool and
// that invalid arguments are rejected before anything is sent.
func TestHomeToolCommand(t *testing.T) {
	loadTestCatalogue(t)
	tests := []struct {
		name    string
		tool    string
		args    string
		want    string
		wantErr bool
	}{
		{name: "lights off", tool: "set_lights", args: `{"room":"kitchen","state":"off"}`, want: "kitchen light off"},
		{name: "living room small lamp", tool: "set_lights", args: `{"room":"living room","state":"on"}`, want: "living room light on"},
		{name: "living room ceiling", tool: "set_lights", args: `{"room":"living room ceiling","state":"on"}`, want: "living room ceiling on"},
		{name: "all lights on", tool: "set_lights", args: `{"room":"all","state":"on"}`, want: "all lights on"},
		{name: "brightness", tool: "set_light_brightness", args: `{"room":"bedroom","percent":50}`, want: "bedroom light brightness 50"},
		{name: "zero brightness", tool: "set_light_brightness", args: `{"room":"office","percent":0}`, want: "office light brightness 0"},
		{name: "ceiling brightness", tool: "set_light_brightness", args: `{"room":"living room ceiling","percent":40}`, want: "living room ceiling brightness 40"},
		{name: "brightness missing room", tool: "set_light_brightness", args: `{"percent":40}`, wantErr: true},
		{name: "brightness empty room", tool: "set_light_brightness", args: `{"room":"","percent":40}`, wantErr: true},
		{name: "color", tool: "set_light_color", args: `{"room":"middle bathroom","color":"FF0000"}`, want: "middle bathroom light color FF0000"},
		{name: "ceiling color", tool: "set_light_color", args: `{"room":"living room ceiling","color":"00ff00"}`, want: "living room ceiling color 00ff00"},
		{name: "color missing room", tool: "set_light_color", args: `{"color":"FF0000"}`, wantErr: true},
		{name: "color empty room", tool: "set_light_color", args: `{"room":"","color":"FF0000"}`, wantErr: true},
		{name: "device action", tool: "set_device", args: `{"action":"tv off"}`, want: "tv off"},
		{name: "printer on", tool: "set_device", args: `{"action":"printer on"}`, want: "printer on"},
		{name: "vacuum start", tool: "set_device", args: `{"action":"vacuum start"}`, want: "vacuum start"},
		{name: "printer off rejected", tool: "set_device", args: `{"action":"printer off"}`, wantErr: true},
		{name: "projector rejected", tool: "set_device", args: `{"action":"bedroom projector on"}`, wantErr: true},
		{name: "automation off", tool: "set_automation", args: `{"room":"all","state":"off"}`, want: "automation off"},
		{name: "automation office off", tool: "set_automation", args: `{"room":"office","state":"off"}`, want: "office automation off"},
		{name: "automation kitchen rejected", tool: "set_automation", args: `{"room":"kitchen","state":"off"}`, wantErr: true},
		{name: "computer wake", tool: "wake_computer", args: `{}`, want: "computer wake"},
		{name: "goodnight rejected", tool: "goodnight", args: ``, wantErr: true},
		{name: "open door", tool: "open_building_door", args: `{}`, want: "building door open"},
		{name: "open door empty args", tool: "open_building_door", args: ``, want: "building door open"},
		{name: "invalid room", tool: "set_lights", args: `{"room":"garage","state":"on"}`, wantErr: true},
		{name: "all not allowed for brightness", tool: "set_light_brightness", args: `{"room":"all","percent":50}`, wantErr: true},
		{name: "invalid brightness room", tool: "set_light_brightness", args: `{"room":"living room","percent":50}`, wantErr: true},
		{name: "invalid color", tool: "set_light_color", args: `{"room":"kitchen","color":"nothex"}`, wantErr: true},
		{name: "living room color rejected", tool: "set_light_color", args: `{"room":"living room","color":"FF0000"}`, wantErr: true},
		{name: "invalid device action", tool: "set_device", args: `{"action":"vacuum on"}`, wantErr: true},
		{name: "brightness above 100", tool: "set_light_brightness", args: `{"room":"kitchen","percent":101}`, wantErr: true},
		{name: "brightness below 0", tool: "set_light_brightness", args: `{"room":"kitchen","percent":-1}`, wantErr: true},
		{name: "brightness missing", tool: "set_light_brightness", args: `{"room":"kitchen"}`, wantErr: true},
		{name: "unknown tool", tool: "set_temperature", args: `{}`, wantErr: true},
		{name: "malformed arguments", tool: "set_lights", args: `{`, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := homeToolCommand(test.tool, test.args)
			if test.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got command %q", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("homeToolCommand: %v", err)
			}
			if got != test.want {
				t.Errorf("command: got %q, want %q", got, test.want)
			}
		})
	}
}

func TestHomeToolsDisabledWithoutCatalogue(t *testing.T) {
	original := homeCatalogue
	homeCatalogue = nil
	t.Cleanup(func() { homeCatalogue = original })

	if definitions := homeToolDefinitions(); len(definitions) != 0 {
		t.Fatalf("home tools with no catalogue: got %d, want 0", len(definitions))
	}
	for _, test := range []struct {
		tool string
		args string
	}{
		{tool: "set_lights", args: `{"room":"kitchen","state":"off"}`},
		{tool: "open_building_door", args: `{}`},
	} {
		if command, err := homeToolCommand(test.tool, test.args); err == nil {
			t.Errorf("homeToolCommand(%q) with no catalogue: got %q, want error", test.tool, command)
		}
	}
}

func TestHomeToolsSkipDisabledCatalogueTargets(t *testing.T) {
	payload := `{
      "commands": [
        {
          "command": "<room> light on|off",
          "target": "room lights",
          "targets": [],
          "actions": ["on", "off"],
          "values": {"room": [], "state": ["on", "off"]}
        },
        {
          "command": "<room> light brightness 0..100",
          "target": "room lights",
          "targets": [],
          "actions": ["brightness"],
          "values": {"room": [], "brightness": {"minimum": 0, "maximum": 100}}
        },
        {
          "command": "automation on|off",
          "target": "automation",
          "targets": [],
          "actions": ["on", "off"],
          "values": {"state": ["on", "off"]}
        },
        {
          "command": "computer wake",
          "target": "computer",
          "targets": ["computer"],
          "actions": ["wake"],
          "values": {}
        },
        {
          "command": "goodnight",
          "target": "house",
          "targets": ["house"],
          "actions": ["goodnight"],
          "values": {}
        }
      ]
    }`
	catalogue, err := parseHomeCommandCatalogue([]byte(payload))
	if err != nil {
		t.Fatalf("parse catalogue: %v", err)
	}
	if len(catalogue.Commands) != 1 {
		t.Fatalf("got %d usable forms, want 1: %+v", len(catalogue.Commands), catalogue.Commands)
	}
	original := homeCatalogue
	homeCatalogue = catalogue
	t.Cleanup(func() { homeCatalogue = original })

	var names []string
	for _, definition := range homeToolDefinitions() {
		names = append(names, definition.Function.Name)
	}
	for _, name := range []string{"set_lights", "set_light_brightness", "set_automation", "set_device", "set_light_color"} {
		if stringInSlice(name, names) {
			t.Errorf("disabled tool %q was offered: %v", name, names)
		}
	}
	for _, name := range []string{"wake_computer", "open_building_door"} {
		if !stringInSlice(name, names) {
			t.Errorf("available tool %q was not offered: %v", name, names)
		}
	}
	if stringInSlice("goodnight", names) {
		t.Errorf("goodnight tool was offered: %v", names)
	}
	if _, err := homeToolCommand("set_lights", `{"room":"kitchen","state":"on"}`); err == nil {
		t.Error("set_lights accepted with no configured target rooms")
	}
	if command, err := homeToolCommand("wake_computer", `{}`); err != nil || command != "computer wake" {
		t.Errorf("wake_computer: got (%q, %v), want computer wake", command, err)
	}
	if command, err := homeToolCommand("goodnight", `{}`); err == nil {
		t.Errorf("goodnight accepted with command %q", command)
	}
}

func TestHomeToolsUseOnlyConfiguredCatalogueControls(t *testing.T) {
	payload := `{
      "commands": [
        {
          "command": "tv on|off",
          "target": "tv",
          "targets": ["tv"],
          "actions": ["on", "off"],
          "values": {}
        }
      ]
    }`
	catalogue, err := parseHomeCommandCatalogue([]byte(payload))
	if err != nil {
		t.Fatalf("parse catalogue: %v", err)
	}
	original := homeCatalogue
	homeCatalogue = catalogue
	t.Cleanup(func() { homeCatalogue = original })

	var names []string
	for _, definition := range homeToolDefinitions() {
		names = append(names, definition.Function.Name)
	}
	if len(names) != 2 || !stringInSlice("set_device", names) || !stringInSlice("open_building_door", names) {
		t.Fatalf("partial catalogue tools: got %v, want set_device and open_building_door", names)
	}
	if command, err := homeToolCommand("set_device", `{"action":"tv on"}`); err != nil || command != "tv on" {
		t.Errorf("tv on: got (%q, %v), want tv on", command, err)
	}
	if _, err := homeToolCommand("set_light_color", `{"room":"kitchen","color":"FF0000"}`); err == nil {
		t.Error("set_light_color should be rejected when the catalogue has no colour form")
	}
	if _, err := homeToolCommand("set_device", `{"action":"printer on"}`); err == nil {
		t.Error("printer action should be rejected when the catalogue has no printer form")
	}
}

func TestSonioxHomeContextWithoutCatalogue(t *testing.T) {
	original := homeCatalogue
	homeCatalogue = nil
	t.Cleanup(func() { homeCatalogue = original })

	context := sonioxHomeContext()
	if strings.Contains(strings.ToLower(context.Text), "door") {
		t.Errorf("unavailable home context mentions the door: %q", context.Text)
	}
	if len(context.Terms) != 0 {
		t.Errorf("unavailable home context terms: got %v, want none", context.Terms)
	}
}

func TestSonioxHomeContextOmitsGoodnight(t *testing.T) {
	loadTestCatalogue(t)

	context := sonioxHomeContext()
	if strings.Contains(strings.ToLower(context.Text), "goodnight") {
		t.Errorf("home context mentions goodnight: %q", context.Text)
	}
	if strings.Contains(strings.ToLower(strings.Join(context.Terms, " ")), "goodnight") {
		t.Errorf("home context terms mention goodnight: %v", context.Terms)
	}
}

// TestValidateHomeCommand_automation verifies that both automation command forms are
// accepted against the catalogue and that rooms brain2 rejects are refused.
func TestValidateHomeCommand_automation(t *testing.T) {
	loadTestCatalogue(t)
	for _, command := range []string{"auto on", "auto off", "auto office off", "auto hallway on", "auto middlebathroom off"} {
		if err := validateHomeCommand(command); err != nil {
			t.Errorf("validateHomeCommand(%q): %v", command, err)
		}
	}
	for _, command := range []string{"auto kitchen off", "auto all off", "auto on office"} {
		if err := validateHomeCommand(command); err == nil {
			t.Errorf("validateHomeCommand(%q): expected an error", command)
		}
	}
}

// TestRunPipelineResponse_executesHomeToolCall covers the whole tool loop: the backend
// asks for set_lights, the command reaches HOME_COMMAND_URL, the result goes back to the
// model saying it was only sent, and the final text reply is spoken.
func TestRunPipelineResponse_executesHomeToolCall(t *testing.T) {
	loadTestCatalogue(t)
	originalAPIKey, originalVoice, originalEndpoint, originalHomeURL :=
		sonioxAPIKey, sonioxVoice, sonioxTTSEndpoint, homeCommandURL
	t.Cleanup(func() {
		sonioxAPIKey, sonioxVoice, sonioxTTSEndpoint, homeCommandURL =
			originalAPIKey, originalVoice, originalEndpoint, originalHomeURL
		if stream := takePendingTTSStream("kitchen"); stream != nil {
			stream.Close()
		}
	})

	type homeCommandRequest struct {
		method  string
		command string
		bodyLen int
	}
	homeRequests := make(chan homeCommandRequest, 1)
	homeServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		homeRequests <- homeCommandRequest{
			method:  request.Method,
			command: request.URL.Query().Get("command"),
			bodyLen: len(body),
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer homeServer.Close()
	homeCommandURL = homeServer.URL

	ttsServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Write([]byte("mp3"))
	}))
	defer ttsServer.Close()
	sonioxAPIKey = "key"
	sonioxVoice = "Sebastian"
	sonioxTTSEndpoint = ttsServer.URL

	type chatRequest struct {
		Model    string               `json:"model"`
		Messages []chatMessage        `json:"messages"`
		Tools    []chatToolDefinition `json:"tools"`
	}
	chatRequests := make(chan chatRequest, 2)
	var calls atomic.Int32
	chatServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var body chatRequest
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			http.Error(writer, "invalid JSON", http.StatusBadRequest)
			return
		}
		chatRequests <- body
		writer.Header().Set("Content-Type", "application/json")
		if calls.Add(1) == 1 {
			json.NewEncoder(writer).Encode(map[string]any{
				"choices": []any{map[string]any{
					"message": map[string]any{
						"role": "assistant",
						"extra_content": map[string]any{
							"google": map[string]any{"thought_signature": "message-sig"},
						},
						"tool_calls": []any{map[string]any{
							"id":   "call_1",
							"type": "function",
							"extra_content": map[string]any{
								"google": map[string]any{"thought_signature": "tool-sig"},
							},
							"function": map[string]any{
								"name":      "set_lights",
								"arguments": `{"room":"kitchen","state":"off"}`,
							},
						}},
					},
				}},
			})
			return
		}
		json.NewEncoder(writer).Encode(map[string]any{
			"choices": []any{map[string]any{
				"message": map[string]any{"role": "assistant", "content": "Lights off."},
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
	pipeline := &pipelineState{transcriptChannel: make(chan string, 1)}
	pipeline.transcriptChannel <- "turn off the kitchen lights"
	written := &bytes.Buffer{}
	if err := runPipelineResponse(written, pipeline, connection, "http://tone", "http://error", "http://reply"); err != nil {
		t.Fatalf("runPipelineResponse: %v", err)
	}

	gotHome := <-homeRequests
	if gotHome.method != http.MethodPost || gotHome.command != "kitchen light off" || gotHome.bodyLen != 0 {
		t.Errorf("home command request: got %+v", gotHome)
	}

	firstChat := <-chatRequests
	if len(firstChat.Tools) != len(enabledToolDefinitions()) {
		t.Errorf("first chat request has %d tools, want %d", len(firstChat.Tools), len(enabledToolDefinitions()))
	}

	secondChat := <-chatRequests
	lastMessage := secondChat.Messages[len(secondChat.Messages)-1]
	if lastMessage.Role != "tool" || lastMessage.ToolCallID != "call_1" {
		t.Fatalf("second chat request last message: got %+v", lastMessage)
	}
	if !strings.Contains(lastMessage.Content, "command sent") || !strings.Contains(lastMessage.Content, "not that it is done") {
		t.Errorf("tool result should say the command was only sent: got %q", lastMessage.Content)
	}
	var assistantMessage *chatMessage
	for index := range secondChat.Messages {
		if len(secondChat.Messages[index].ToolCalls) > 0 {
			assistantMessage = &secondChat.Messages[index]
			break
		}
	}
	if assistantMessage == nil {
		t.Fatal("second chat request did not echo the assistant tool-call message")
	}
	var messageExtra, toolExtra struct {
		Google struct {
			ThoughtSignature string `json:"thought_signature"`
		} `json:"google"`
	}
	if err := json.Unmarshal(assistantMessage.ExtraContent, &messageExtra); err != nil || messageExtra.Google.ThoughtSignature != "message-sig" {
		t.Errorf("assistant message extra_content was not preserved: got %s (%v)", assistantMessage.ExtraContent, err)
	}
	if err := json.Unmarshal(assistantMessage.ToolCalls[0].ExtraContent, &toolExtra); err != nil || toolExtra.Google.ThoughtSignature != "tool-sig" {
		t.Errorf("tool call extra_content was not preserved: got %s (%v)", assistantMessage.ToolCalls[0].ExtraContent, err)
	}

	spokenText := ""
	for _, event := range sentEvents(t, written) {
		if event.GetEventType() != api.VoiceAssistantEvent_VOICE_ASSISTANT_TTS_START {
			continue
		}
		for _, data := range event.GetData() {
			if data.GetName() == "text" {
				spokenText = data.GetValue()
			}
		}
	}
	if spokenText != "Lights off." {
		t.Errorf("spoken reply: got %q, want %q", spokenText, "Lights off.")
	}
}

// TestExecuteHomeToolCall_failureResult verifies that invalid arguments and a non-2xx
// Gweet response both become a failed tool result rather than a Go error.
func TestExecuteHomeToolCall_failureResult(t *testing.T) {
	loadTestCatalogue(t)
	originalHomeURL := homeCommandURL
	t.Cleanup(func() { homeCommandURL = originalHomeURL })

	homeServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusInternalServerError)
	}))
	defer homeServer.Close()
	homeCommandURL = homeServer.URL

	invalidCall := chatToolCall{ID: "call_1", Type: "function"}
	invalidCall.Function.Name = "set_lights"
	invalidCall.Function.Arguments = `{"room":"garage","state":"on"}`
	if result := executeHomeToolCall(context.Background(), invalidCall); !strings.HasPrefix(result, "failed:") {
		t.Errorf("invalid argument result: got %q, want failed prefix", result)
	}

	failingCall := chatToolCall{ID: "call_2", Type: "function"}
	failingCall.Function.Name = "set_lights"
	failingCall.Function.Arguments = `{"room":"kitchen","state":"off"}`
	if result := executeHomeToolCall(context.Background(), failingCall); !strings.HasPrefix(result, "failed:") || !strings.Contains(result, "500") {
		t.Errorf("HTTP failure result: got %q, want failed prefix with status", result)
	}

	var redirectTargetHits atomic.Int32
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		redirectTargetHits.Add(1)
		writer.WriteHeader(http.StatusOK)
	}))
	defer redirectTarget.Close()
	redirectServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, redirectTarget.URL, http.StatusFound)
	}))
	defer redirectServer.Close()
	homeCommandURL = redirectServer.URL
	result := executeHomeToolCall(context.Background(), failingCall)
	if !strings.HasPrefix(result, "failed:") || !strings.Contains(result, "302") {
		t.Errorf("redirect result: got %q, want failed result with 302", result)
	}
	if strings.Contains(result, redirectServer.URL) {
		t.Errorf("redirect result leaked the home command URL: %q", result)
	}
	if redirectTargetHits.Load() != 0 {
		t.Error("home command client followed a redirect")
	}
}

// TestRunPipelineResponse_toolsDisabledRejectsToolCall verifies that a backend with
// tools disabled cannot execute home commands: a stray tool call is an error, plays the
// error sound, and leaves the conversation history untouched.
func TestRunPipelineResponse_toolsDisabledRejectsToolCall(t *testing.T) {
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
					"tool_calls": []any{map[string]any{
						"id":   "call_1",
						"type": "function",
						"function": map[string]any{
							"name":      "set_lights",
							"arguments": `{"room":"kitchen","state":"off"}`,
						},
					}},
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
			Tools:   false,
		},
		history: []chatMessage{{Role: "user", Content: "earlier turn"}},
	}
	pipeline := &pipelineState{transcriptChannel: make(chan string, 1)}
	pipeline.transcriptChannel <- "turn off the kitchen lights"
	written := &bytes.Buffer{}
	if err := runPipelineResponse(written, pipeline, connection, "http://tone", "http://error", "http://reply"); err != nil {
		t.Fatalf("runPipelineResponse: %v", err)
	}
	if homeCommands.Load() != 0 {
		t.Errorf("home commands sent: got %d, want 0", homeCommands.Load())
	}
	if len(connection.history) != 1 || connection.history[0].Content != "earlier turn" {
		t.Errorf("history should not change after the error, got %v", connection.history)
	}
	sawError := false
	sawErrorSound := false
	for _, event := range sentEvents(t, written) {
		switch event.GetEventType() {
		case api.VoiceAssistantEvent_VOICE_ASSISTANT_ERROR:
			sawError = true
		case api.VoiceAssistantEvent_VOICE_ASSISTANT_TTS_END:
			for _, data := range event.GetData() {
				if data.GetName() == "url" && data.GetValue() == "http://error" {
					sawErrorSound = true
				}
			}
		}
	}
	if !sawError || !sawErrorSound {
		t.Errorf("expected an error event and error sound, got error=%t errorSound=%t", sawError, sawErrorSound)
	}
}

// TestRequestReply_toolCallLimit verifies that a backend which keeps returning tool calls
// stops at the fixed model-call limit, reports an error, and does not execute the tool
// calls from the final allowed response.
func TestRequestReply_toolCallLimit(t *testing.T) {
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

	var calls atomic.Int32
	chatServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		writer.Header().Set("Content-Type", "application/json")
		json.NewEncoder(writer).Encode(map[string]any{
			"choices": []any{map[string]any{
				"message": map[string]any{
					"role": "assistant",
					"tool_calls": []any{map[string]any{
						"id":   "call_1",
						"type": "function",
						"function": map[string]any{
							"name":      "set_automation",
							"arguments": `{"room":"all","state":"on"}`,
						},
					}},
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
	if _, _, err := connection.requestReply("turn automation on"); err == nil {
		t.Fatal("expected an error when the model-call limit is reached")
	}
	if got := calls.Load(); got != maxChatModelCalls {
		t.Errorf("model calls: got %d, want %d", got, maxChatModelCalls)
	}
	if got := homeCommands.Load(); got != maxChatModelCalls-1 {
		t.Errorf("home commands sent: got %d, want %d", got, maxChatModelCalls-1)
	}
}
