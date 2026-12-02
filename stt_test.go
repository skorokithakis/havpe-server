package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// receivedSTTMessage is one decoded input_audio_chunk received by the fake STT server.
type receivedSTTMessage struct {
	audioData []byte
	commit    bool
}

// startFakeSTTServer starts a WebSocket server that decodes every audio chunk it
// receives and forwards it to the returned channel in arrival order. The handler waits
// for release before upgrading, so a test can queue audio while the worker's dial is
// still blocked and prove that nothing is written before the handshake completes.
func startFakeSTTServer(t *testing.T, release <-chan struct{}) (*httptest.Server, chan receivedSTTMessage) {
	t.Helper()

	messages := make(chan receivedSTTMessage, 64)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		<-release
		conn, err := upgrader.Upgrade(writer, request, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var message struct {
				AudioBase64 string `json:"audio_base_64"`
				Commit      bool   `json:"commit"`
			}
			if err := json.Unmarshal(data, &message); err != nil {
				return
			}
			audioData, err := base64.StdEncoding.DecodeString(message.AudioBase64)
			if err != nil {
				return
			}
			messages <- receivedSTTMessage{audioData: audioData, commit: message.Commit}
		}
	}))
	t.Cleanup(server.Close)
	return server, messages
}

// TestSTTWorker_forwardsAudioInOrderThenCommit verifies that chunks queued while the
// worker is still dialing reach ElevenLabs in the same order, followed by the commit.
func TestSTTWorker_forwardsAudioInOrderThenCommit(t *testing.T) {
	release := make(chan struct{})
	server, messages := startFakeSTTServer(t, release)
	sttURL := "ws" + strings.TrimPrefix(server.URL, "http")

	worker := startSTTWorker(providerElevenLabs, sttURL, "test-key", make(chan string, 1))
	defer worker.stop()

	chunks := [][]byte{{0x01}, {0x02, 0x03}, {0x04, 0x05, 0x06}}
	for _, chunk := range chunks {
		worker.enqueue(sttAudioItem{audioData: chunk})
	}
	worker.enqueue(sttAudioItem{commit: true})

	// The server handler is still blocked on release, so nothing can have been written
	// yet. Failing here but continuing is safe: release is closed below regardless.
	select {
	case received := <-messages:
		t.Errorf("server received a message before the WebSocket handshake completed: %+v", received)
	default:
	}

	// Release the handshake only after every chunk and the commit are queued, so the
	// worker can only drain the queue once it has connected.
	close(release)

	for index, want := range chunks {
		select {
		case received := <-messages:
			if !bytes.Equal(received.audioData, want) {
				t.Fatalf("message %d audio: got %x, want %x", index, received.audioData, want)
			}
			if received.commit {
				t.Fatalf("message %d unexpectedly has commit set", index)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for audio message %d", index)
		}
	}

	select {
	case received := <-messages:
		if !received.commit {
			t.Error("final message should be the commit")
		}
		if len(received.audioData) != 0 {
			t.Errorf("commit message should carry no audio, got %d bytes", len(received.audioData))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for commit")
	}
}

// TestSTTWorker_dialFailureClosesTranscriptChannel verifies that a failed dial closes the
// transcript channel immediately so the run fails fast instead of waiting out the timeout.
func TestSTTWorker_dialFailureClosesTranscriptChannel(t *testing.T) {
	// Bind a port and close it so the dial is refused deterministically.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	address := listener.Addr().String()
	listener.Close()

	transcriptChannel := make(chan string, 1)
	worker := startSTTWorker(providerElevenLabs, "ws://"+address, "test-key", transcriptChannel)
	defer worker.stop()

	select {
	case _, ok := <-transcriptChannel:
		if ok {
			t.Error("transcript channel should be closed, not carry a transcript")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("transcript channel was not closed after the dial failed")
	}
}

// sonioxFrame is one WebSocket frame received by the fake Soniox STT server.
type sonioxFrame struct {
	messageType int
	payload     []byte
}

// nextSonioxFrame waits for the next frame from the fake Soniox server.
func nextSonioxFrame(t *testing.T, frames <-chan sonioxFrame) sonioxFrame {
	t.Helper()
	select {
	case frame := <-frames:
		return frame
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a Soniox WebSocket frame")
		return sonioxFrame{}
	}
}

// startFakeSonioxSTTServer upgrades a connection and forwards every frame it receives to
// the returned channel, so a test can assert the order of the start message, audio, and
// finalize request. The Authorization header is forwarded so bearer auth can be checked.
func startFakeSonioxSTTServer(t *testing.T) (*httptest.Server, chan sonioxFrame, <-chan string) {
	t.Helper()

	frames := make(chan sonioxFrame, 64)
	authHeaders := make(chan string, 1)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		authHeaders <- request.Header.Get("Authorization")
		conn, err := upgrader.Upgrade(writer, request, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			messageType, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			frames <- sonioxFrame{messageType: messageType, payload: append([]byte(nil), data...)}
		}
	}))
	t.Cleanup(server.Close)
	return server, frames, authHeaders
}

// TestSTTWorker_sonioxSendsConfigBeforeAudioThenFinalize verifies the write order the
// Soniox protocol requires: the JSON start message first, then raw binary audio frames,
// then the finalize control message that maps to the VAD commit.
func TestSTTWorker_sonioxSendsConfigBeforeAudioThenFinalize(t *testing.T) {
	originalLanguage := currentSettings.SttLanguage
	currentSettings.SttLanguage = "en"
	t.Cleanup(func() { currentSettings.SttLanguage = originalLanguage })

	server, frames, authHeaders := startFakeSonioxSTTServer(t)
	worker := startSTTWorker(providerSoniox, "ws"+strings.TrimPrefix(server.URL, "http"), "test-key", make(chan string, 1))
	defer worker.stop()

	chunks := [][]byte{{0x01}, {0x02, 0x03}}
	for _, chunk := range chunks {
		worker.enqueue(sttAudioItem{audioData: chunk})
	}
	worker.enqueue(sttAudioItem{commit: true})

	select {
	case auth := <-authHeaders:
		if auth != "Bearer test-key" {
			t.Errorf("Authorization header: got %q, want %q", auth, "Bearer test-key")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the Soniox connection")
	}

	configFrame := nextSonioxFrame(t, frames)
	if configFrame.messageType != websocket.TextMessage {
		t.Fatalf("start message type: got %d, want text", configFrame.messageType)
	}
	var config struct {
		Model         string   `json:"model"`
		AudioFormat   string   `json:"audio_format"`
		SampleRate    int      `json:"sample_rate"`
		NumChannels   int      `json:"num_channels"`
		LanguageHints []string `json:"language_hints"`
	}
	if err := json.Unmarshal(configFrame.payload, &config); err != nil {
		t.Fatalf("unmarshal start message: %v", err)
	}
	if config.Model != "stt-rt-v6" {
		t.Errorf("model: got %q, want %q", config.Model, "stt-rt-v6")
	}
	if config.AudioFormat != "pcm_s16le" {
		t.Errorf("audio_format: got %q, want %q", config.AudioFormat, "pcm_s16le")
	}
	if config.SampleRate != 16000 {
		t.Errorf("sample_rate: got %d, want 16000", config.SampleRate)
	}
	if config.NumChannels != 1 {
		t.Errorf("num_channels: got %d, want 1", config.NumChannels)
	}
	if len(config.LanguageHints) != 1 || config.LanguageHints[0] != "en" {
		t.Errorf("language_hints: got %v, want [en]", config.LanguageHints)
	}
	var rawConfig map[string]json.RawMessage
	if err := json.Unmarshal(configFrame.payload, &rawConfig); err != nil {
		t.Fatalf("unmarshal start message fields: %v", err)
	}
	if _, ok := rawConfig["api_key"]; ok {
		t.Error("start message must not contain api_key; it is deprecated")
	}

	for index, want := range chunks {
		frame := nextSonioxFrame(t, frames)
		if frame.messageType != websocket.BinaryMessage {
			t.Fatalf("audio frame %d type: got %d, want binary", index, frame.messageType)
		}
		if !bytes.Equal(frame.payload, want) {
			t.Errorf("audio frame %d: got %x, want %x", index, frame.payload, want)
		}
	}

	finalizeFrame := nextSonioxFrame(t, frames)
	if finalizeFrame.messageType != websocket.TextMessage {
		t.Fatalf("finalize frame type: got %d, want text", finalizeFrame.messageType)
	}
	var control struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(finalizeFrame.payload, &control); err != nil {
		t.Fatalf("unmarshal finalize message: %v", err)
	}
	if control.Type != "finalize" {
		t.Errorf("control type: got %q, want %q", control.Type, "finalize")
	}
}

// TestReadSonioxSTTMessages_joinsFinalTokensUntilFin verifies that provisional tokens are
// ignored, final tokens split across several frames are concatenated (including the space
// tokens Soniox emits), the <end> and <fin> markers are not spoken, the transcript is
// trimmed, and a final token after <fin> in the same frame is not appended.
func TestReadSonioxSTTMessages_joinsFinalTokensUntilFin(t *testing.T) {
	responses := []string{
		`{"tokens":[{"text":"Hel","is_final":false},{"text":"lo","is_final":false}]}`,
		`{"tokens":[{"text":"Hello","is_final":true},{"text":" ","is_final":true}]}`,
		`{"tokens":[{"text":"world","is_final":true},{"text":" ","is_final":true},{"text":"<end>","is_final":true},{"text":"<fin>","is_final":true},{"text":"IGNORED","is_final":true}]}`,
	}

	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		conn, err := upgrader.Upgrade(writer, request, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		// Consume the start message so the client finishes connecting before responses
		// are written; otherwise the close can race the client's config write.
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		for _, response := range responses {
			if err := conn.WriteMessage(websocket.TextMessage, []byte(response)); err != nil {
				return
			}
		}
	}))
	t.Cleanup(server.Close)

	transcriptChannel := make(chan string, 1)
	worker := startSTTWorker(providerSoniox, "ws"+strings.TrimPrefix(server.URL, "http"), "test-key", transcriptChannel)
	defer worker.stop()

	select {
	case transcript, ok := <-transcriptChannel:
		if !ok {
			t.Fatal("transcript channel closed before a transcript arrived")
		}
		if transcript != "Hello world" {
			t.Errorf("transcript: got %q, want %q", transcript, "Hello world")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the Soniox transcript")
	}
}
