package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

type fakeGeminiLiveServer struct {
	t              *testing.T
	server         *httptest.Server
	setups         chan map[string]any
	clientMessages chan map[string]any
	connReady      chan *websocket.Conn
}

func startFakeGeminiLiveServer(t *testing.T, apiKey string) *fakeGeminiLiveServer {
	t.Helper()
	fake := &fakeGeminiLiveServer{
		t:              t,
		setups:         make(chan map[string]any, 1),
		clientMessages: make(chan map[string]any, 256),
		connReady:      make(chan *websocket.Conn, 1),
	}
	upgrader := websocket.Upgrader{CheckOrigin: func(_ *http.Request) bool { return true }}
	fake.server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get("x-goog-api-key") != apiKey {
			http.Error(writer, "unauthorized", http.StatusUnauthorized)
			return
		}
		conn, err := upgrader.Upgrade(writer, request, nil)
		if err != nil {
			t.Errorf("fake Gemini Live upgrade: %v", err)
			return
		}
		defer conn.Close()

		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var setup map[string]any
		if err := json.Unmarshal(data, &setup); err != nil {
			t.Errorf("fake Gemini Live parse setup: %v", err)
			return
		}
		fake.setups <- setup
		if err := conn.WriteJSON(map[string]any{"setupComplete": map[string]any{}}); err != nil {
			t.Errorf("fake Gemini Live send setupComplete: %v", err)
			return
		}
		fake.connReady <- conn
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var message map[string]any
			if err := json.Unmarshal(data, &message); err != nil {
				t.Errorf("fake Gemini Live parse client message: %v", err)
				return
			}
			select {
			case fake.clientMessages <- message:
			default:
				t.Errorf("fake Gemini Live client message channel full")
				return
			}
		}
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

func (fake *fakeGeminiLiveServer) wsURL() string {
	return strings.Replace(fake.server.URL, "http://", "ws://", 1)
}

func (fake *fakeGeminiLiveServer) waitSetup(t *testing.T) map[string]any {
	t.Helper()
	select {
	case setup := <-fake.setups:
		return setup
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Gemini Live setup")
		return nil
	}
}

func (fake *fakeGeminiLiveServer) waitConn(t *testing.T) *websocket.Conn {
	t.Helper()
	select {
	case conn := <-fake.connReady:
		return conn
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Gemini Live connection")
		return nil
	}
}

func (fake *fakeGeminiLiveServer) waitClientMessage(t *testing.T) map[string]any {
	t.Helper()
	select {
	case message := <-fake.clientMessages:
		return message
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Gemini Live client message")
		return nil
	}
}

func writeFakeServerMessage(t *testing.T, conn *websocket.Conn, message any) {
	t.Helper()
	if err := conn.SetWriteDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("set fake Gemini Live write deadline: %v", err)
	}
	if err := conn.WriteJSON(message); err != nil {
		t.Fatalf("write fake Gemini Live message: %v", err)
	}
}

func startTestLiveSession(t *testing.T, tools bool, idleTimeout time.Duration, queueSize int) (*liveSession, *fakeGeminiLiveServer, *websocket.Conn, *chatBackend, map[string]any) {
	t.Helper()
	loadTestCatalogue(t)
	backend := &chatBackend{
		Name:         "live",
		Live:         true,
		APIKey:       "test-live-secret",
		Model:        "gemini-live-1",
		SystemPrompt: "Be brief.",
		Tools:        tools,
	}
	fake := startFakeGeminiLiveServer(t, backend.APIKey)
	backend.BaseURL = fake.wsURL()
	session, err := newLiveSession(liveSessionConfig{
		backend:           backend,
		deviceName:        "kitchen",
		idleTimeout:       idleTimeout,
		playbackQueueSize: queueSize,
	})
	if err != nil {
		t.Fatalf("newLiveSession: %v", err)
	}
	t.Cleanup(func() {
		session.stop()
		select {
		case <-session.done():
		case <-time.After(2 * time.Second):
			t.Errorf("live session did not stop during cleanup")
		}
	})
	setup := fake.waitSetup(t)
	conn := fake.waitConn(t)
	return session, fake, conn, backend, setup
}

func waitSessionDone(t *testing.T, session *liveSession, timeout time.Duration) {
	t.Helper()
	select {
	case <-session.done():
	case <-time.After(timeout):
		t.Fatal("timed out waiting for live session to end")
	}
}

func waitForQueueLength(t *testing.T, session *liveSession, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if len(session.audio()) == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for playback queue length %d (got %d)", want, len(session.audio()))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func streamSilentAudioUntilDone(session *liveSession) {
	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-session.done():
				return
			case <-ticker.C:
				_ = session.sendAudio(make([]byte, 1024))
			}
		}
	}()
}

func liveSetupDeclarations(t *testing.T, setup map[string]any) []map[string]any {
	t.Helper()
	setupObject, ok := setup["setup"].(map[string]any)
	if !ok {
		t.Fatalf("setup message has no setup object: %#v", setup)
	}
	tools, ok := setupObject["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Fatalf("setup tools: %#v", setupObject["tools"])
	}
	tool, ok := tools[0].(map[string]any)
	if !ok {
		t.Fatalf("setup tool: %#v", tools[0])
	}
	rawDeclarations, ok := tool["functionDeclarations"].([]any)
	if !ok {
		t.Fatalf("setup functionDeclarations: %#v", tool["functionDeclarations"])
	}
	declarations := make([]map[string]any, 0, len(rawDeclarations))
	for _, raw := range rawDeclarations {
		declaration, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("function declaration is not an object: %#v", raw)
		}
		declarations = append(declarations, declaration)
	}
	return declarations
}

func declarationNames(declarations []map[string]any) map[string]bool {
	names := make(map[string]bool, len(declarations))
	for _, declaration := range declarations {
		name, _ := declaration["name"].(string)
		names[name] = true
	}
	return names
}

func TestLiveBackendConfiguration(t *testing.T) {
	t.Setenv("HAVPE_TEST_LIVE_KEY", "live-key")
	t.Setenv("HAVPE_TEST_CHAT_KEY", "chat-key")

	path := writeJSONFile(t, "backends.json", `{
		"default": "gemini-live",
		"devices": {"kitchen": "gemini-live"},
		"backends": {
			"gemini-live": {
				"live": true,
				"api_key_env": "HAVPE_TEST_LIVE_KEY",
				"model": "gemini-live-1",
				"system_prompt": "Be brief.",
				"tools": true
			}
		}
	}`)
	config, err := loadBackends(path)
	if err != nil {
		t.Fatalf("loadBackends: %v", err)
	}
	backend := config.Default
	if backend == nil || !backend.Live || backend.BaseURL != geminiLiveEndpoint ||
		backend.APIKey != "live-key" || backend.Model != "gemini-live-1" ||
		backend.SystemPrompt != "Be brief." || !backend.Tools {
		t.Fatalf("live backend: got %+v", backend)
	}
	if config.usesSoniox() {
		t.Error("a Live-only configuration should not require Soniox")
	}
	if !config.usesTools() {
		t.Error("a Live backend with tools enabled should report usesTools")
	}
	connection := &connectionState{deviceName: "kitchen", backend: backend}
	if _, _, err := connection.requestReply("hello"); err == nil || !strings.Contains(err.Error(), "Gemini Live") {
		t.Errorf("requestReply on a Live backend: got error %v", err)
	}

	t.Run("mixed configuration still uses Soniox", func(t *testing.T) {
		mixedPath := writeJSONFile(t, "mixed.json", `{
			"default": "gemini-live",
			"devices": {"kitchen": "gemini-live", "office": "chat"},
			"backends": {
				"gemini-live": {
					"live": true,
					"api_key_env": "HAVPE_TEST_LIVE_KEY",
					"model": "gemini-live-1"
				},
				"chat": {
					"base_url": "https://chat.example/v1",
					"api_key_env": "HAVPE_TEST_CHAT_KEY",
					"model": "chat-model"
				}
			}
		}`)
		mixed, err := loadBackends(mixedPath)
		if err != nil {
			t.Fatalf("loadBackends mixed: %v", err)
		}
		if !mixed.usesSoniox() {
			t.Error("a mixed configuration with a chat device should require Soniox")
		}
	})

	t.Run("live custom websocket url", func(t *testing.T) {
		customPath := writeJSONFile(t, "custom.json", `{
			"default": "gemini-live",
			"backends": {
				"gemini-live": {
					"live": true,
					"base_url": "ws://127.0.0.1:1234/live",
					"api_key": "inline-key",
					"model": "models/gemini-live-1"
				}
			}
		}`)
		custom, err := loadBackends(customPath)
		if err != nil {
			t.Fatalf("loadBackends custom: %v", err)
		}
		if custom.Default.BaseURL != "ws://127.0.0.1:1234/live" || custom.Default.APIKey != "inline-key" {
			t.Errorf("custom live backend: got %+v", custom.Default)
		}
	})

	t.Run("invalid live configuration", func(t *testing.T) {
		cases := []string{
			`{"default":"live","backends":{"live":{"live":true,"api_key_env":"HAVPE_TEST_MISSING_LIVE_KEY","model":"gemini-live-1"}}}`,
			`{"default":"live","backends":{"live":{"live":true,"api_key_env":"HAVPE_TEST_LIVE_KEY"}}}`,
			`{"default":"live","backends":{"live":{"live":true,"base_url":"https://not-websocket.example","api_key_env":"HAVPE_TEST_LIVE_KEY","model":"gemini-live-1"}}}`,
			`{"default":"live","backends":{"live":{"live":true,"api_key":"   ","model":"gemini-live-1"}}}`,
		}
		t.Setenv("HAVPE_TEST_MISSING_LIVE_KEY", "")
		for index, content := range cases {
			invalidPath := writeJSONFile(t, fmt.Sprintf("invalid-%d.json", index), content)
			if _, err := loadBackends(invalidPath); err == nil {
				t.Errorf("case %d: expected an error", index)
			} else if strings.Contains(err.Error(), "live-key") {
				t.Errorf("case %d: error leaked the API key: %v", index, err)
			}
		}
	})
}

func TestLiveSessionSetupAudioAndInterruption(t *testing.T) {
	session, fake, conn, _, setup := startTestLiveSession(t, true, 5*time.Second, 8)
	setupObject := setup["setup"].(map[string]any)
	if setupObject["model"] != "models/gemini-live-1" {
		t.Errorf("setup model: got %v", setupObject["model"])
	}
	generationConfig, ok := setupObject["generationConfig"].(map[string]any)
	if !ok {
		t.Fatalf("setup generationConfig: %#v", setupObject["generationConfig"])
	}
	modalities, ok := generationConfig["responseModalities"].([]any)
	if !ok || len(modalities) != 1 || modalities[0] != "AUDIO" {
		t.Errorf("setup responseModalities: %#v", generationConfig["responseModalities"])
	}
	inputAudioTranscription, ok := setupObject["inputAudioTranscription"].(map[string]any)
	if !ok || len(inputAudioTranscription) != 0 {
		t.Errorf("setup inputAudioTranscription: %#v", setupObject["inputAudioTranscription"])
	}
	systemInstruction, ok := setupObject["systemInstruction"].(map[string]any)
	if !ok {
		t.Fatalf("setup systemInstruction: %#v", setupObject["systemInstruction"])
	}
	parts, ok := systemInstruction["parts"].([]any)
	if !ok || len(parts) != 1 || parts[0].(map[string]any)["text"] != "Be brief." {
		t.Errorf("setup systemInstruction parts: %#v", systemInstruction["parts"])
	}
	declarations := liveSetupDeclarations(t, setup)
	declarationsByName := make(map[string]map[string]any, len(declarations))
	for _, declaration := range declarations {
		name, _ := declaration["name"].(string)
		declarationsByName[name] = declaration
	}
	for _, want := range []string{
		"set_lights", "set_light_brightness", "set_light_color", "set_device",
		"set_automation", "wake_computer", "open_building_door",
	} {
		declaration := declarationsByName[want]
		if declaration == nil {
			t.Errorf("setup is missing tool %q", want)
			continue
		}
		if _, ok := declaration["parametersJsonSchema"].(map[string]any); !ok {
			t.Errorf("tool %q has no parametersJsonSchema: %#v", want, declaration)
		}
		if _, exists := declaration["parameters"]; exists {
			t.Errorf("tool %q still uses parameters instead of parametersJsonSchema: %#v", want, declaration)
		}
	}
	endDeclaration := declarationsByName["end_conversation"]
	if endDeclaration == nil {
		t.Error("setup is missing end_conversation")
	} else {
		if _, exists := endDeclaration["parametersJsonSchema"]; exists {
			t.Errorf("end_conversation has parametersJsonSchema: %#v", endDeclaration)
		}
		if _, exists := endDeclaration["parameters"]; exists {
			t.Errorf("end_conversation has parameters: %#v", endDeclaration)
		}
	}
	for _, forbidden := range []string{"reply", "goodnight", "list_shortcuts", "create_shortcut", "update_shortcut", "delete_shortcut"} {
		if declarationsByName[forbidden] != nil {
			t.Errorf("setup exposes forbidden tool %q", forbidden)
		}
	}
	lightsSchema := declarationsByName["set_lights"]["parametersJsonSchema"].(map[string]any)
	if lightsSchema["type"] != "object" {
		t.Errorf("set_lights schema type: got %v, want object", lightsSchema["type"])
	}
	lightsProperties, ok := lightsSchema["properties"].(map[string]any)
	if !ok {
		t.Fatalf("set_lights schema properties: %#v", lightsSchema["properties"])
	}
	roomProperty, ok := lightsProperties["room"].(map[string]any)
	if !ok || roomProperty["type"] != "string" {
		t.Errorf("set_lights room property: %#v", lightsProperties["room"])
	} else if enum, ok := roomProperty["enum"].([]any); !ok || len(enum) == 0 {
		t.Errorf("set_lights room enum: %#v", roomProperty["enum"])
	} else {
		values := map[string]bool{}
		for _, value := range enum {
			values[value.(string)] = true
		}
		for _, want := range []string{"living room", "living room ceiling", "all"} {
			if !values[want] {
				t.Errorf("set_lights room enum is missing %q: %#v", want, enum)
			}
		}
	}
	required, ok := lightsSchema["required"].([]any)
	if !ok || len(required) != 2 || required[0] != "room" || required[1] != "state" {
		t.Errorf("set_lights required: %#v", lightsSchema["required"])
	}
	brightnessSchema := declarationsByName["set_light_brightness"]["parametersJsonSchema"].(map[string]any)
	brightnessProperties := brightnessSchema["properties"].(map[string]any)
	percentProperty := brightnessProperties["percent"].(map[string]any)
	if percentProperty["type"] != "integer" || percentProperty["minimum"] != float64(0) || percentProperty["maximum"] != float64(100) {
		t.Errorf("set_light_brightness percent property: %#v", percentProperty)
	}

	input := []byte{0x01, 0x02, 0x03, 0x04}
	if err := session.sendAudio(input); err != nil {
		t.Fatalf("sendAudio: %v", err)
	}
	audioMessage := fake.waitClientMessage(t)
	realtimeInput := audioMessage["realtimeInput"].(map[string]any)
	audioBlob := realtimeInput["audio"].(map[string]any)
	if audioBlob["mimeType"] != "audio/pcm;rate=16000" {
		t.Errorf("input audio mimeType: got %v", audioBlob["mimeType"])
	}
	decodedInput, err := base64.StdEncoding.DecodeString(audioBlob["data"].(string))
	if err != nil {
		t.Fatalf("decode sent audio: %v", err)
	}
	if string(decodedInput) != string(input) {
		t.Errorf("input audio: got %x, want %x", decodedInput, input)
	}

	firstOutput := []byte{0x11, 0x22, 0x33}
	writeFakeServerMessage(t, conn, map[string]any{
		"serverContent": map[string]any{
			"modelTurn": map[string]any{
				"parts": []any{map[string]any{
					"inlineData": map[string]any{
						"mimeType": "audio/pcm;rate=24000",
						"data":     base64.StdEncoding.EncodeToString(firstOutput),
					},
				}},
			},
		},
	})
	select {
	case got := <-session.audio():
		if string(got) != string(firstOutput) {
			t.Errorf("output audio: got %x, want %x", got, firstOutput)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Gemini Live output audio")
	}

	queued := [][]byte{{0x01}, {0x02}, {0x03}}
	for _, chunk := range queued {
		writeFakeServerMessage(t, conn, map[string]any{
			"serverContent": map[string]any{
				"modelTurn": map[string]any{
					"parts": []any{map[string]any{
						"inlineData": map[string]any{
							"mimeType": "audio/pcm;rate=24000",
							"data":     base64.StdEncoding.EncodeToString(chunk),
						},
					}},
				},
			},
		})
	}
	waitForQueueLength(t, session, len(queued), 2*time.Second)
	writeFakeServerMessage(t, conn, map[string]any{
		"serverContent": map[string]any{"interrupted": true},
	})
	waitForQueueLength(t, session, 0, 2*time.Second)
	select {
	case got := <-session.audio():
		t.Errorf("interruption did not clear queued audio: got %x", got)
	case <-time.After(50 * time.Millisecond):
	}
	select {
	case <-session.interrupted():
	case <-time.After(2 * time.Second):
		t.Fatal("interruption did not signal playback consumers")
	}

	afterInterruption := []byte{0x44, 0x55}
	writeFakeServerMessage(t, conn, map[string]any{
		"serverContent": map[string]any{
			"modelTurn": map[string]any{
				"parts": []any{map[string]any{
					"inlineData": map[string]any{
						"mimeType": "audio/pcm;rate=24000",
						"data":     base64.StdEncoding.EncodeToString(afterInterruption),
					},
				}},
			},
		},
	})
	select {
	case got := <-session.audio():
		if string(got) != string(afterInterruption) {
			t.Errorf("audio after interruption: got %x, want %x", got, afterInterruption)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for audio after interruption")
	}

	session.stop()
	waitSessionDone(t, session, 2*time.Second)
	if session.endReason() != liveEndReasonStopped {
		t.Errorf("end reason: got %s, want stopped", session.endReason())
	}
	if session.err() != nil {
		t.Errorf("stop error: got %v, want nil", session.err())
	}
	select {
	case chunk := <-session.audio():
		t.Errorf("audio queue was not cleared on stop: got %x", chunk)
	default:
	}
	if err := session.sendAudio([]byte{0x01}); err != errLiveSessionClosed {
		t.Errorf("sendAudio after stop: got %v, want %v", err, errLiveSessionClosed)
	}
}

func TestLiveSessionToolsAndEndConversation(t *testing.T) {
	originalHomeURL := homeCommandURL
	t.Cleanup(func() { homeCommandURL = originalHomeURL })
	commands := make(chan string, 4)
	homeServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		commands <- request.URL.Query().Get("command")
		writer.WriteHeader(http.StatusOK)
	}))
	defer homeServer.Close()
	homeCommandURL = homeServer.URL

	session, fake, conn, _, _ := startTestLiveSession(t, true, 5*time.Second, 8)

	writeFakeServerMessage(t, conn, map[string]any{
		"toolCall": map[string]any{
			"functionCalls": []any{
				map[string]any{
					"id":   "call-1",
					"name": "set_lights",
					"args": map[string]any{"room": "kitchen", "state": "off"},
				},
				map[string]any{
					"id":   "call-2",
					"name": "list_shortcuts",
					"args": map[string]any{},
				},
			},
		},
	})
	responsesByID := map[string]map[string]any{}
	for len(responsesByID) < 2 {
		message := fake.waitClientMessage(t)
		toolResponse := message["toolResponse"].(map[string]any)
		for _, rawResponse := range toolResponse["functionResponses"].([]any) {
			response := rawResponse.(map[string]any)
			id, _ := response["id"].(string)
			responsesByID[id] = response
		}
	}
	first := responsesByID["call-1"]
	if first == nil || first["name"] != "set_lights" {
		t.Errorf("set_lights tool response: %#v", first)
	} else if result := first["response"].(map[string]any)["result"].(string); !strings.Contains(result, "command sent: kitchen light off") {
		t.Errorf("set_lights tool response result: %q", result)
	}
	second := responsesByID["call-2"]
	if second == nil || second["name"] != "list_shortcuts" {
		t.Errorf("list_shortcuts tool response: %#v", second)
	} else if result := second["response"].(map[string]any)["result"].(string); !strings.HasPrefix(result, "failed: unknown tool") {
		t.Errorf("list_shortcuts tool response result: %q", result)
	}
	select {
	case command := <-commands:
		if command != "kitchen light off" {
			t.Errorf("home command: got %q, want kitchen light off", command)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for home command")
	}
	select {
	case <-commands:
		t.Error("unsupported tool should not send a home command")
	default:
	}
	select {
	case <-session.done():
		t.Fatal("session ended after a home tool call")
	default:
	}

	writeFakeServerMessage(t, conn, map[string]any{
		"toolCall": map[string]any{
			"functionCalls": []any{map[string]any{
				"id":   "call-3",
				"name": "end_conversation",
				"args": map[string]any{},
			}},
		},
	})
	endResponse := fake.waitClientMessage(t)
	endToolResponse := endResponse["toolResponse"].(map[string]any)
	endResponses := endToolResponse["functionResponses"].([]any)
	if len(endResponses) != 1 {
		t.Fatalf("end conversation tool responses: got %d, want 1", len(endResponses))
	}
	endFirst := endResponses[0].(map[string]any)
	if endFirst["name"] != "end_conversation" || endFirst["response"].(map[string]any)["result"] != "ending conversation" {
		t.Errorf("end conversation response: %#v", endFirst)
	}
	waitSessionDone(t, session, 2*time.Second)
	if session.endReason() != liveEndReasonEndConversation {
		t.Errorf("end reason: got %s, want end conversation", session.endReason())
	}
	if session.err() != nil {
		t.Errorf("end conversation error: got %v, want nil", session.err())
	}
}

func TestLiveSessionToolsDisabled(t *testing.T) {
	session, fake, conn, _, setup := startTestLiveSession(t, false, 5*time.Second, 8)
	names := declarationNames(liveSetupDeclarations(t, setup))
	if len(names) != 1 || !names["end_conversation"] {
		t.Errorf("tools-disabled declarations: got %#v, want only end_conversation", names)
	}

	writeFakeServerMessage(t, conn, map[string]any{
		"toolCall": map[string]any{
			"functionCalls": []any{map[string]any{
				"id":   "call-1",
				"name": "set_lights",
				"args": map[string]any{"room": "kitchen", "state": "on"},
			}},
		},
	})
	responseMessage := fake.waitClientMessage(t)
	responses := responseMessage["toolResponse"].(map[string]any)["functionResponses"].([]any)
	result := responses[0].(map[string]any)["response"].(map[string]any)["result"].(string)
	if !strings.HasPrefix(result, "failed: unknown tool") {
		t.Errorf("tools-disabled tool result: %q", result)
	}
	session.stop()
	waitSessionDone(t, session, 2*time.Second)
}

func TestLiveSessionIdleTimeout(t *testing.T) {
	t.Run("continuous silent input still times out", func(t *testing.T) {
		session, _, _, _, _ := startTestLiveSession(t, false, 150*time.Millisecond, 8)
		streamSilentAudioUntilDone(session)
		select {
		case <-session.done():
			t.Fatal("session ended before the idle timeout")
		case <-time.After(80 * time.Millisecond):
		}
		waitSessionDone(t, session, 2*time.Second)
		if session.endReason() != liveEndReasonIdle {
			t.Errorf("end reason: got %s, want idle timeout", session.endReason())
		}
		if session.err() != nil {
			t.Errorf("idle timeout error: got %v, want nil", session.err())
		}
	})

	t.Run("active speech prevents idle timeout", func(t *testing.T) {
		session, _, conn, _, _ := startTestLiveSession(t, false, 150*time.Millisecond, 8)
		streamSilentAudioUntilDone(session)
		writeFakeServerMessage(t, conn, map[string]any{
			"voiceActivity": map[string]any{"type": "ACTIVITY_START"},
		})
		select {
		case <-session.done():
			t.Fatal("session ended while the user was speaking")
		case <-time.After(300 * time.Millisecond):
		}
		writeFakeServerMessage(t, conn, map[string]any{
			"voiceActivity": map[string]any{"type": "ACTIVITY_END"},
		})
		waitSessionDone(t, session, 2*time.Second)
		if session.endReason() != liveEndReasonIdle {
			t.Errorf("end reason: got %s, want idle timeout", session.endReason())
		}
	})

	t.Run("playback prevents idle timeout", func(t *testing.T) {
		session, _, _, _, _ := startTestLiveSession(t, false, 150*time.Millisecond, 8)
		session.setPlaybackIdle(func() bool { return false })
		select {
		case <-session.done():
			t.Fatal("session ended while playback was active")
		case <-time.After(300 * time.Millisecond):
		}
		session.setPlaybackIdle(func() bool { return true })
		waitSessionDone(t, session, 2*time.Second)
		if session.endReason() != liveEndReasonIdle {
			t.Errorf("end reason: got %s, want idle timeout", session.endReason())
		}
	})

	t.Run("queued playback prevents idle timeout until drained", func(t *testing.T) {
		session, _, conn, _, _ := startTestLiveSession(t, false, 150*time.Millisecond, 8)
		audio := []byte{0x10, 0x20}
		writeFakeServerMessage(t, conn, map[string]any{
			"serverContent": map[string]any{
				"modelTurn": map[string]any{
					"parts": []any{map[string]any{
						"inlineData": map[string]any{
							"mimeType": "audio/pcm;rate=24000",
							"data":     base64.StdEncoding.EncodeToString(audio),
						},
					}},
				},
			},
		})
		waitForQueueLength(t, session, 1, 2*time.Second)
		select {
		case <-session.done():
			t.Fatal("session ended while audio was queued for playback")
		case <-time.After(300 * time.Millisecond):
		}
		got := <-session.audio()
		if string(got) != string(audio) {
			t.Errorf("queued audio: got %x, want %x", got, audio)
		}
		waitSessionDone(t, session, 2*time.Second)
		if session.endReason() != liveEndReasonIdle {
			t.Errorf("end reason: got %s, want idle timeout", session.endReason())
		}
	})

	t.Run("pending tool call prevents idle timeout until it finishes", func(t *testing.T) {
		originalHomeURL := homeCommandURL
		t.Cleanup(func() { homeCommandURL = originalHomeURL })
		requestStarted := make(chan struct{})
		release := make(chan struct{})
		homeServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			close(requestStarted)
			select {
			case <-release:
				writer.WriteHeader(http.StatusOK)
			case <-request.Context().Done():
			}
		}))
		defer homeServer.Close()
		homeCommandURL = homeServer.URL

		session, fake, conn, _, _ := startTestLiveSession(t, true, 150*time.Millisecond, 8)
		writeFakeServerMessage(t, conn, map[string]any{
			"toolCall": map[string]any{
				"functionCalls": []any{map[string]any{
					"id":   "call-slow",
					"name": "set_lights",
					"args": map[string]any{"room": "kitchen", "state": "off"},
				}},
			},
		})
		select {
		case <-requestStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("home tool request did not start")
		}
		select {
		case <-session.done():
			t.Fatalf("session ended while a tool call was pending: %s", session.endReason())
		case <-time.After(300 * time.Millisecond):
		}
		close(release)
		responseMessage := fake.waitClientMessage(t)
		responses := responseMessage["toolResponse"].(map[string]any)["functionResponses"].([]any)
		if len(responses) != 1 {
			t.Fatalf("tool responses: got %d, want 1", len(responses))
		}
		select {
		case <-session.done():
			t.Fatal("session ended immediately after the tool call finished")
		case <-time.After(50 * time.Millisecond):
		}
		waitSessionDone(t, session, 2*time.Second)
		if session.endReason() != liveEndReasonIdle {
			t.Errorf("end reason: got %s, want idle timeout", session.endReason())
		}
	})
}

func TestLiveSessionPlaybackQueueOverflowDiscardsTurnAndKeepsSession(t *testing.T) {
	originalLogOutput := log.Writer()
	t.Cleanup(func() { log.SetOutput(originalLogOutput) })
	logBuffer := &safeBuffer{}
	log.SetOutput(logBuffer)

	session, _, conn, _, _ := startTestLiveSession(t, false, 5*time.Second, 2)
	for index := 0; index < 4; index++ {
		writeFakeServerMessage(t, conn, map[string]any{
			"serverContent": map[string]any{
				"modelTurn": map[string]any{
					"parts": []any{map[string]any{
						"inlineData": map[string]any{
							"mimeType": "audio/pcm;rate=24000",
							"data":     base64.StdEncoding.EncodeToString([]byte{byte(index)}),
						},
					}},
				},
			},
		})
	}
	waitForQueueLength(t, session, 2, 2*time.Second)
	// Interruption is processed after all four same-turn chunks, so by the time the
	// queue is cleared all overflow handling for the turn has run.
	writeFakeServerMessage(t, conn, map[string]any{
		"serverContent": map[string]any{"interrupted": true},
	})
	waitForQueueLength(t, session, 0, 2*time.Second)
	select {
	case <-session.interrupted():
	case <-time.After(2 * time.Second):
		t.Fatal("interruption did not signal playback consumers")
	}
	if got := strings.Count(string(logBuffer.snapshot()), "playback queue full"); got != 1 {
		t.Errorf("overflow log lines: got %d, want 1", got)
	}
	select {
	case <-session.done():
		t.Fatalf("session ended after playback queue overflow: %v", session.err())
	default:
	}

	next := []byte{0x7a}
	writeFakeServerMessage(t, conn, map[string]any{
		"serverContent": map[string]any{
			"modelTurn": map[string]any{
				"parts": []any{map[string]any{
					"inlineData": map[string]any{
						"mimeType": "audio/pcm;rate=24000",
						"data":     base64.StdEncoding.EncodeToString(next),
					},
				}},
			},
		},
	})
	waitForQueueLength(t, session, 1, 2*time.Second)
	select {
	case got := <-session.audio():
		if string(got) != string(next) {
			t.Errorf("audio after interruption: got %x, want %x", got, next)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for audio after interruption")
	}
}

func TestLiveSessionPlaybackQueueOverflowResetsOnTurnComplete(t *testing.T) {
	session, _, conn, _, _ := startTestLiveSession(t, false, 5*time.Second, 2)
	for index := 0; index < 3; index++ {
		writeFakeServerMessage(t, conn, map[string]any{
			"serverContent": map[string]any{
				"modelTurn": map[string]any{
					"parts": []any{map[string]any{
						"inlineData": map[string]any{
							"mimeType": "audio/pcm;rate=24000",
							"data":     base64.StdEncoding.EncodeToString([]byte{byte(index)}),
						},
					}},
				},
			},
		})
	}
	waitForQueueLength(t, session, 2, 2*time.Second)
	writeFakeServerMessage(t, conn, map[string]any{
		"serverContent": map[string]any{"turnComplete": true},
	})
	for expected := byte(0); expected < 2; expected++ {
		select {
		case got := <-session.audio():
			if len(got) != 1 || got[0] != expected {
				t.Errorf("queued chunk %d: got %x, want %02x", expected, got, expected)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for queued chunk %d", expected)
		}
	}
	waitForQueueLength(t, session, 0, 2*time.Second)

	next := []byte{0x7b}
	writeFakeServerMessage(t, conn, map[string]any{
		"serverContent": map[string]any{
			"modelTurn": map[string]any{
				"parts": []any{map[string]any{
					"inlineData": map[string]any{
						"mimeType": "audio/pcm;rate=24000",
						"data":     base64.StdEncoding.EncodeToString(next),
					},
				}},
			},
		},
	})
	waitForQueueLength(t, session, 1, 2*time.Second)
	select {
	case got := <-session.audio():
		if string(got) != string(next) {
			t.Errorf("next-turn audio: got %x, want %x", got, next)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for next-turn audio")
	}
	select {
	case <-session.done():
		t.Fatalf("session ended after playback queue overflow: %v", session.err())
	default:
	}
}

func TestLiveSessionInputQueueOverflowBlocksWithoutDropping(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	session := &liveSession{
		config:      liveSessionConfig{deviceName: "kitchen", inputQueueSize: 1},
		ctx:         ctx,
		cancel:      cancel,
		inputQueue:  make(chan []byte, 1),
		doneChannel: make(chan struct{}),
	}
	if err := session.sendAudio([]byte{1}); err != nil {
		t.Fatalf("first sendAudio: %v", err)
	}
	second := make(chan error, 1)
	go func() { second <- session.sendAudio([]byte{2}) }()
	select {
	case err := <-second:
		t.Fatalf("sendAudio returned while the input queue was full: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	cancel()
	select {
	case err := <-second:
		if err != errLiveSessionClosed {
			t.Errorf("blocked sendAudio after cancel: got %v, want %v", err, errLiveSessionClosed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelling the session did not unblock sendAudio")
	}
	if got := len(session.inputQueue); got != 1 {
		t.Errorf("queued audio after overflow: got %d chunks, want 1", got)
	}
}

func TestLiveSessionToolCallCancellation(t *testing.T) {
	session, _, conn, _, _ := startTestLiveSession(t, true, 5*time.Second, 8)
	writeFakeServerMessage(t, conn, map[string]any{
		"toolCallCancellation": map[string]any{"ids": []any{"call-1"}},
	})
	output := []byte{0x7f}
	writeFakeServerMessage(t, conn, map[string]any{
		"serverContent": map[string]any{
			"modelTurn": map[string]any{
				"parts": []any{map[string]any{
					"inlineData": map[string]any{
						"mimeType": "audio/pcm;rate=24000",
						"data":     base64.StdEncoding.EncodeToString(output),
					},
				}},
			},
		},
	})
	select {
	case got := <-session.audio():
		if string(got) != string(output) {
			t.Errorf("audio after tool cancellation: got %x, want %x", got, output)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for audio after tool cancellation")
	}
	select {
	case <-session.done():
		t.Fatalf("session ended after tool cancellation: %v", session.err())
	default:
	}
}

func TestLiveSessionDialErrorDoesNotLeakKey(t *testing.T) {
	secret := "super-secret-live-key"
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, "unauthorized", http.StatusUnauthorized)
	}))
	defer server.Close()

	backend := &chatBackend{
		Name:    "live",
		Live:    true,
		APIKey:  secret,
		Model:   "gemini-live-1",
		BaseURL: strings.Replace(server.URL, "http://", "ws://", 1),
	}
	session, err := newLiveSession(liveSessionConfig{backend: backend, deviceName: "kitchen"})
	if err != nil {
		t.Fatalf("newLiveSession: %v", err)
	}
	waitSessionDone(t, session, 2*time.Second)
	if session.err() == nil {
		t.Fatal("expected a connection error")
	}
	if strings.Contains(session.err().Error(), secret) {
		t.Errorf("connection error leaked the API key: %v", session.err())
	}
	if session.endReason() != liveEndReasonError {
		t.Errorf("end reason: got %s, want error", session.endReason())
	}
}

func TestSanitizeLiveErrorRedactsKey(t *testing.T) {
	secret := "secret key&more"
	raw := fmt.Errorf("request to https://example?key=%s&alt=%s failed",
		secret, url.QueryEscape(secret))
	sanitized := sanitizeLiveError(raw, secret)
	if strings.Contains(sanitized.Error(), secret) || strings.Contains(sanitized.Error(), url.QueryEscape(secret)) {
		t.Errorf("sanitized error still contains the secret: %v", sanitized)
	}
	if !strings.Contains(sanitized.Error(), "[redacted]") {
		t.Errorf("sanitized error does not mention redaction: %v", sanitized)
	}
}

func TestNewLiveSessionRejectsInvalidConfig(t *testing.T) {
	cases := []liveSessionConfig{
		{},
		{backend: &chatBackend{Name: "chat"}},
		{backend: &chatBackend{Name: "live", Live: true, Model: "gemini-live-1"}},
		{backend: &chatBackend{Name: "live", Live: true, APIKey: "key"}},
		{backend: &chatBackend{Name: "live", Live: true, APIKey: "key", Model: "m", BaseURL: "https://example"}},
	}
	for index, config := range cases {
		if session, err := newLiveSession(config); err == nil {
			session.stop()
			t.Errorf("case %d: expected a configuration error", index)
		}
	}
}

func TestLiveSessionCancelledToolCallCannotStart(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	session := &liveSession{toolCalls: make(map[string]*pendingLiveToolCall)}
	pending := &pendingLiveToolCall{ctx: ctx, cancel: cancel}
	session.toolCalls["call-1"] = pending
	session.cancelToolCalls([]string{"call-1"})
	if session.beginPendingToolCall("call-1", pending) {
		t.Error("cancelled tool call was allowed to start")
	}
	if !pending.isCancelled() {
		t.Error("cancelled tool call was not marked cancelled")
	}
	if session.toolCalls["call-1"] != nil {
		t.Error("cancelled tool call was not removed from pending calls")
	}
}

func TestLiveSessionHomeToolCancellationStopsWork(t *testing.T) {
	originalHomeURL := homeCommandURL
	t.Cleanup(func() { homeCommandURL = originalHomeURL })

	requestStarted := make(chan struct{})
	requestCanceled := make(chan struct{})
	var requests atomic.Int32
	homeServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if requests.Add(1) == 1 {
			close(requestStarted)
			<-request.Context().Done()
			close(requestCanceled)
			return
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer homeServer.Close()
	homeCommandURL = homeServer.URL

	session, fake, conn, _, _ := startTestLiveSession(t, true, 5*time.Second, 8)
	writeFakeServerMessage(t, conn, map[string]any{
		"toolCall": map[string]any{
			"functionCalls": []any{map[string]any{
				"id":   "call-1",
				"name": "set_lights",
				"args": map[string]any{"room": "kitchen", "state": "off"},
			}},
		},
	})
	select {
	case <-requestStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("home tool request did not start")
	}
	writeFakeServerMessage(t, conn, map[string]any{
		"toolCallCancellation": map[string]any{"ids": []any{"call-1"}},
	})
	select {
	case <-requestCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("home tool request was not cancelled")
	}
	select {
	case message := <-fake.clientMessages:
		t.Fatalf("cancelled home tool sent a response: %v", message)
	case <-time.After(100 * time.Millisecond):
	}
	select {
	case <-session.done():
		t.Fatalf("session ended after tool cancellation: %v", session.err())
	default:
	}

	writeFakeServerMessage(t, conn, map[string]any{
		"toolCall": map[string]any{
			"functionCalls": []any{map[string]any{
				"id":   "call-2",
				"name": "set_lights",
				"args": map[string]any{"room": "kitchen", "state": "on"},
			}},
		},
	})
	responseMessage := fake.waitClientMessage(t)
	responses := responseMessage["toolResponse"].(map[string]any)["functionResponses"].([]any)
	response := responses[0].(map[string]any)
	if response["id"] != "call-2" || response["name"] != "set_lights" {
		t.Errorf("tool response after cancellation: %#v", response)
	}
	if result := response["response"].(map[string]any)["result"].(string); !strings.Contains(result, "command sent: kitchen light on") {
		t.Errorf("tool result after cancellation: %q", result)
	}
}

func TestLiveSessionIdleClockStartsAtSetupComplete(t *testing.T) {
	backend := &chatBackend{
		Name:   "live",
		Live:   true,
		APIKey: "test-live-secret",
		Model:  "gemini-live-1",
	}
	fake := startFakeGeminiLiveServer(t, backend.APIKey)
	header := http.Header{}
	header.Set("x-goog-api-key", backend.APIKey)
	conn, response, err := websocket.DefaultDialer.Dial(fake.wsURL(), header)
	if err != nil {
		if response != nil && response.Body != nil {
			response.Body.Close()
		}
		t.Fatalf("dial fake Gemini Live: %v", err)
	}
	defer conn.Close()

	session := &liveSession{
		config:       liveSessionConfig{backend: backend, idleTimeout: 100 * time.Millisecond},
		lastActivity: time.Now().Add(-time.Hour),
	}
	startedAt := time.Now()
	if err := session.performSetup(conn); err != nil {
		t.Fatalf("performSetup: %v", err)
	}
	session.stateMutex.Lock()
	lastActivity := session.lastActivity
	session.stateMutex.Unlock()
	if !lastActivity.After(startedAt) {
		t.Fatalf("setupComplete did not start the idle clock: last activity %v is not after setup started at %v",
			lastActivity, startedAt)
	}
}

func TestLiveSessionInputTranscriptionPreventsIdleTimeout(t *testing.T) {
	session, _, conn, _, _ := startTestLiveSession(t, false, 400*time.Millisecond, 8)
	for index := 0; index < 10; index++ {
		select {
		case <-session.done():
			t.Fatalf("session ended while input transcription was active: %s", session.endReason())
		default:
		}
		writeFakeServerMessage(t, conn, map[string]any{
			"serverContent": map[string]any{
				"inputTranscription": map[string]any{"text": "hello"},
			},
		})
		time.Sleep(100 * time.Millisecond)
	}
	waitSessionDone(t, session, 3*time.Second)
	if session.endReason() != liveEndReasonIdle {
		t.Errorf("end reason: got %s, want idle timeout", session.endReason())
	}
}

func TestLiveSessionIdleStartsAfterActivityStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session := &liveSession{
		config:       liveSessionConfig{idleTimeout: 50 * time.Millisecond},
		ctx:          ctx,
		cancel:       cancel,
		idleActive:   true,
		lastActivity: time.Now().Add(-time.Hour),
	}
	if session.idleExpired() {
		t.Fatal("idle timeout fired on the tick that saw activity stop")
	}
	if session.idleExpired() {
		t.Fatal("idle timeout fired before the timeout after activity stopped")
	}
	session.stateMutex.Lock()
	session.lastActivity = time.Now().Add(-time.Hour)
	session.stateMutex.Unlock()
	if !session.idleExpired() {
		t.Error("idle timeout did not fire after the timeout with no activity")
	}
}

func TestLiveSessionHeldToolCallCancelledBeforeResponseWrite(t *testing.T) {
	originalHomeURL := homeCommandURL
	t.Cleanup(func() { homeCommandURL = originalHomeURL })
	commands := make(chan string, 1)
	homeServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		commands <- request.URL.Query().Get("command")
		writer.WriteHeader(http.StatusOK)
	}))
	defer homeServer.Close()
	homeCommandURL = homeServer.URL

	session, fake, conn, _, _ := startTestLiveSession(t, true, 5*time.Second, 8)
	session.writeMutex.Lock()
	writeFakeServerMessage(t, conn, map[string]any{
		"toolCall": map[string]any{
			"functionCalls": []any{map[string]any{
				"id":   "call-1",
				"name": "set_lights",
				"args": map[string]any{"room": "kitchen", "state": "off"},
			}},
		},
	})
	select {
	case command := <-commands:
		if command != "kitchen light off" {
			t.Errorf("home command: got %q, want kitchen light off", command)
		}
	case <-time.After(2 * time.Second):
		session.writeMutex.Unlock()
		t.Fatal("home tool request did not run")
	}
	session.toolCallsMutex.Lock()
	registered := session.toolCalls["call-1"] != nil
	session.toolCallsMutex.Unlock()
	if !registered {
		session.writeMutex.Unlock()
		t.Fatal("tool call was removed before acquiring the write lock")
	}
	writeFakeServerMessage(t, conn, map[string]any{
		"toolCallCancellation": map[string]any{"ids": []any{"call-1"}},
	})
	deadline := time.Now().Add(2 * time.Second)
	for {
		session.toolCallsMutex.Lock()
		stillRegistered := session.toolCalls["call-1"] != nil
		session.toolCallsMutex.Unlock()
		if !stillRegistered {
			break
		}
		if time.Now().After(deadline) {
			session.writeMutex.Unlock()
			t.Fatal("cancellation did not remove the pending tool call")
		}
		time.Sleep(5 * time.Millisecond)
	}
	session.writeMutex.Unlock()
	select {
	case message := <-fake.clientMessages:
		t.Fatalf("cancelled tool call sent a response after the write lock was released: %v", message)
	case <-time.After(100 * time.Millisecond):
	}
	select {
	case <-session.done():
		t.Fatalf("session ended after tool cancellation: %v", session.err())
	default:
	}
}

func TestLiveSessionHomeToolTimeoutReturnsFailure(t *testing.T) {
	originalHomeURL := homeCommandURL
	t.Cleanup(func() { homeCommandURL = originalHomeURL })
	originalTimeout := liveHomeToolTimeout
	t.Cleanup(func() { liveHomeToolTimeout = originalTimeout })
	liveHomeToolTimeout = 50 * time.Millisecond

	requestStarted := make(chan struct{})
	requestEnded := make(chan struct{})
	homeServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		close(requestStarted)
		<-request.Context().Done()
		close(requestEnded)
	}))
	defer homeServer.Close()
	homeCommandURL = homeServer.URL

	session, fake, conn, _, _ := startTestLiveSession(t, true, 5*time.Second, 8)
	writeFakeServerMessage(t, conn, map[string]any{
		"toolCall": map[string]any{
			"functionCalls": []any{map[string]any{
				"id":   "call-timeout",
				"name": "set_lights",
				"args": map[string]any{"room": "kitchen", "state": "off"},
			}},
		},
	})
	select {
	case <-requestStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("home tool request did not start")
	}
	responseMessage := fake.waitClientMessage(t)
	responses := responseMessage["toolResponse"].(map[string]any)["functionResponses"].([]any)
	if len(responses) != 1 {
		t.Fatalf("tool responses: got %d, want 1", len(responses))
	}
	response := responses[0].(map[string]any)
	if response["id"] != "call-timeout" || response["name"] != "set_lights" {
		t.Errorf("timed-out tool response: %#v", response)
	}
	result := response["response"].(map[string]any)["result"].(string)
	if !strings.Contains(result, "failed:") || !strings.Contains(result, "home command timed out") {
		t.Errorf("timed-out tool result: got %q, want a failed home command timeout result", result)
	}
	select {
	case <-requestEnded:
	case <-time.After(2 * time.Second):
		t.Fatal("timed-out home tool request was not cancelled")
	}
	select {
	case <-session.done():
		t.Fatalf("session ended after home tool timeout: %v", session.err())
	default:
	}
}
