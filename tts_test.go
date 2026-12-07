package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// trackedReadCloser records whether it was closed so tests can assert that the handler
// releases the upstream response instead of leaking it.
type trackedReadCloser struct {
	io.Reader
	closed atomic.Bool
}

func (reader *trackedReadCloser) Close() error {
	reader.closed.Store(true)
	return nil
}

// gatedReader yields its first chunk immediately and blocks the rest until release is
// closed, so a test can tell whether the handler forwarded audio before the upstream
// body finished.
type gatedReader struct {
	first     []byte
	rest      []byte
	release   chan struct{}
	delivered bool
}

func (reader *gatedReader) Read(buffer []byte) (int, error) {
	if !reader.delivered {
		reader.delivered = true
		return copy(buffer, reader.first), nil
	}
	<-reader.release
	if len(reader.rest) == 0 {
		return 0, io.EOF
	}
	read := copy(buffer, reader.rest)
	reader.rest = reader.rest[read:]
	return read, nil
}

// TestHandleTTSAudio_streamsBeforeUpstreamFinishes verifies that the handler forwards
// each chunk as it arrives instead of buffering the whole upstream body, that the reply
// is served only to the device it was prepared for, and that the stream is one-shot:
// the handler closes it, and a second fetch gets a 404.
func TestHandleTTSAudio_streamsBeforeUpstreamFinishes(t *testing.T) {
	// The space forces the URL to be escaped, which is how a device name with a friendly
	// spelling travels through the device-facing reply URL.
	deviceName := "living room"
	otherDeviceName := "kitchen"
	t.Cleanup(func() {
		for _, name := range []string{deviceName, otherDeviceName} {
			if stream := takePendingTTSStream(name).stream; stream != nil {
				stream.Close()
			}
		}
	})

	release := make(chan struct{})
	upstream := &trackedReadCloser{Reader: &gatedReader{
		first:   []byte("first"),
		rest:    []byte("second"),
		release: release,
	}}
	setPendingTTSStream(deviceName, upstream, time.Time{})

	// The handler is registered on a ServeMux exactly as main() registers it, so the
	// device name is taken from the real routing path rather than passed by hand.
	mux := http.NewServeMux()
	mux.HandleFunc("/tts/{file}", handleTTSAudio)
	server := httptest.NewServer(mux)
	defer server.Close()
	replyURL := server.URL + "/tts/" + url.PathEscape(deviceName) + ".mp3"

	// A fetch for a device with nothing waiting must be a 404 that leaves the other
	// device's reply in place for the device it belongs to.
	other, err := server.Client().Get(server.URL + "/tts/" + url.PathEscape(otherDeviceName) + ".mp3")
	if err != nil {
		t.Fatalf("GET reply of other device: %v", err)
	}
	other.Body.Close()
	if other.StatusCode != http.StatusNotFound {
		t.Errorf("fetch for device without a pending reply: got %d, want %d", other.StatusCode, http.StatusNotFound)
	}

	response, err := server.Client().Get(replyURL)
	if err != nil {
		t.Fatalf("GET %s: %v", replyURL, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: got status %d, want %d", replyURL, response.StatusCode, http.StatusOK)
	}

	if got := response.Header.Get("Content-Type"); got != "audio/mpeg" {
		t.Errorf("Content-Type: got %q, want %q", got, "audio/mpeg")
	}

	// The first chunk must arrive while the upstream is still blocked; if the handler
	// buffered the body, this read would not complete until release is closed.
	firstChunk := make([]byte, len("first"))
	firstRead := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(response.Body, firstChunk)
		firstRead <- err
	}()
	select {
	case err := <-firstRead:
		if err != nil {
			close(release)
			t.Fatalf("read first chunk: %v", err)
		}
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("handler did not forward the first chunk before the upstream body finished")
	}
	if string(firstChunk) != "first" {
		t.Fatalf("first chunk: got %q, want %q", firstChunk, "first")
	}

	close(release)
	rest, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read remaining body: %v", err)
	}
	if string(rest) != "second" {
		t.Errorf("remaining body: got %q, want %q", rest, "second")
	}
	if !upstream.closed.Load() {
		t.Error("handler should close the TTS stream when the transfer ends")
	}

	second, err := server.Client().Get(replyURL)
	if err != nil {
		t.Fatalf("second GET %s: %v", replyURL, err)
	}
	defer second.Body.Close()
	if second.StatusCode != http.StatusNotFound {
		t.Errorf("second fetch status: got %d, want %d", second.StatusCode, http.StatusNotFound)
	}
}

// TestHandleTTSAudio_rejectsMalformedPath verifies that a reply URL without the
// ".mp3" suffix is a 404 that leaves the device's pending reply untouched, so a request
// that never could have played audio does not consume the reply.
func TestHandleTTSAudio_rejectsMalformedPath(t *testing.T) {
	deviceName := "kitchen"
	pending := &trackedReadCloser{Reader: strings.NewReader("audio")}
	setPendingTTSStream(deviceName, pending, time.Time{})
	t.Cleanup(func() {
		if stream := takePendingTTSStream(deviceName).stream; stream != nil {
			stream.Close()
		}
	})

	// Registered with the same pattern as main() so the routing is covered as well.
	mux := http.NewServeMux()
	mux.HandleFunc("/tts/{file}", handleTTSAudio)
	server := httptest.NewServer(mux)
	defer server.Close()

	for _, path := range []string{"/tts/kitchen", "/tts/kitchen.wav", "/tts/kitchen.mp3/x", "/tts/"} {
		response, err := server.Client().Get(server.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s: got status %d, want %d", path, response.StatusCode, http.StatusNotFound)
		}
	}

	if stream := takePendingTTSStream(deviceName).stream; stream != pending {
		t.Error("a malformed reply URL should leave the device's pending reply in place")
	}
	if pending.closed.Load() {
		t.Error("a malformed reply URL should not close the device's pending reply")
	}
}

// TestSetPendingTTSStream_closesReplacedStream verifies that opening a new TTS stream
// closes one the device never fetched, so abandoned response bodies do not leak.
func TestSetPendingTTSStream_closesReplacedStream(t *testing.T) {
	deviceName := "kitchen"
	t.Cleanup(func() {
		if stream := takePendingTTSStream(deviceName).stream; stream != nil {
			stream.Close()
		}
	})

	unread := &trackedReadCloser{Reader: strings.NewReader("old")}
	setPendingTTSStream(deviceName, unread, time.Time{})
	setPendingTTSStream(deviceName, io.NopCloser(strings.NewReader("new")), time.Time{})

	if !unread.closed.Load() {
		t.Error("replacing an unread TTS stream should close it")
	}

	// Replies are per device, so a reply prepared for another device must not touch this
	// device's unread stream.
	stillUnread := &trackedReadCloser{Reader: strings.NewReader("mine")}
	setPendingTTSStream(deviceName, stillUnread, time.Time{})
	otherUnread := &trackedReadCloser{Reader: strings.NewReader("other")}
	setPendingTTSStream("living room", otherUnread, time.Time{})
	if stillUnread.closed.Load() {
		t.Error("a reply for another device should not close this device's unread stream")
	}
	if stream := takePendingTTSStream(deviceName).stream; stream != stillUnread {
		t.Error("this device's pending stream should be kept apart from the other device's reply")
	}
	if stream := takePendingTTSStream("living room").stream; stream != otherUnread {
		t.Error("the other device's pending stream should be kept apart from this device's")
	}
	otherUnread.Close()
}

// capturedTTSRequest is what the fake Soniox TTS server saw.
type capturedTTSRequest struct {
	method        string
	authorization string
	contentType   string
	body          map[string]interface{}
}

// TestOpenTTSSpeechStream_sonioxRequest verifies the exact request Soniox TTS expects:
// a bearer token, the tts-rt-v2 model, the configured voice and language, mp3 output, and
// the current speed setting.
func TestOpenTTSSpeechStream_sonioxRequest(t *testing.T) {
	originalProviders := activeProviders
	settingsMutex.Lock()
	originalLanguage := currentSettings.SttLanguage
	originalSpeed := currentSettings.TtsSpeed
	currentSettings.SttLanguage = "de"
	currentSettings.TtsSpeed = 1.2
	settingsMutex.Unlock()
	t.Cleanup(func() {
		activeProviders = originalProviders
		settingsMutex.Lock()
		currentSettings.SttLanguage = originalLanguage
		currentSettings.TtsSpeed = originalSpeed
		settingsMutex.Unlock()
	})

	requests := make(chan capturedTTSRequest, 1)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var body map[string]interface{}
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			http.Error(writer, "invalid JSON", http.StatusBadRequest)
			return
		}
		requests <- capturedTTSRequest{
			method:        request.Method,
			authorization: request.Header.Get("Authorization"),
			contentType:   request.Header.Get("Content-Type"),
			body:          body,
		}
		writer.Header().Set("Content-Type", "audio/mpeg")
		writer.Write([]byte("mp3"))
	}))
	defer server.Close()

	activeProviders = providerConfig{
		ttsProvider:       providerSoniox,
		sonioxAPIKey:      "soniox-key",
		sonioxVoice:       "Sebastian",
		sonioxTTSEndpoint: server.URL,
	}

	stream, err := openTTSSpeechStream("Hello there")
	if err != nil {
		t.Fatalf("openTTSSpeechStream: %v", err)
	}
	audio, err := io.ReadAll(stream)
	stream.Close()
	if err != nil {
		t.Fatalf("read TTS stream: %v", err)
	}
	if string(audio) != "mp3" {
		t.Errorf("TTS audio: got %q, want %q", audio, "mp3")
	}

	select {
	case request := <-requests:
		if request.method != http.MethodPost {
			t.Errorf("method: got %q, want POST", request.method)
		}
		if request.authorization != "Bearer soniox-key" {
			t.Errorf("Authorization: got %q, want %q", request.authorization, "Bearer soniox-key")
		}
		if request.contentType != "application/json" {
			t.Errorf("Content-Type: got %q, want application/json", request.contentType)
		}
		want := map[string]interface{}{
			"model":        "tts-rt-v2",
			"text":         "Hello there",
			"voice":        "Sebastian",
			"language":     "de",
			"audio_format": "mp3",
			"speed":        1.2,
		}
		for key, wantValue := range want {
			if got := request.body[key]; got != wantValue {
				t.Errorf("body[%q]: got %v, want %v", key, got, wantValue)
			}
		}
		if len(request.body) != len(want) {
			t.Errorf("body has %d fields, want %d: %v", len(request.body), len(want), request.body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for the TTS request")
	}
}

// TestPostWebhook_substitutesPlaceholders verifies that $device and $transcript reach
// the webhook as JSON-escaped values whatever characters they contain, that a payload
// without $device still works, and that the literal text "$device" spoken by the user is
// not mistaken for the placeholder.
func TestPostWebhook_substitutesPlaceholders(t *testing.T) {
	originalURL := webhookURL
	originalPayload := webhookPayload
	t.Cleanup(func() {
		webhookURL = originalURL
		webhookPayload = originalPayload
	})

	requestBodies := make(chan []byte, 1)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			http.Error(writer, "read body", http.StatusInternalServerError)
			return
		}
		requestBodies <- body
		writer.Write([]byte(`{"response":"done"}`))
	}))
	defer server.Close()
	webhookURL = server.URL

	deviceName := `kitchen "speaker" \`
	transcript := `turn on $device <light>`
	tests := []struct {
		name    string
		payload string
		want    map[string]string
	}{
		{
			name:    "both placeholders",
			payload: `{"device":"$device","text":"$transcript"}`,
			want: map[string]string{
				"device": deviceName,
				"text":   transcript,
			},
		},
		{
			name:    "no device placeholder",
			payload: `{"text":"$transcript","source":"havpe"}`,
			want: map[string]string{
				"text":   transcript,
				"source": "havpe",
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			webhookPayload = test.payload
			response, err := postWebhook(transcript, deviceName)
			if err != nil {
				t.Fatalf("postWebhook: %v", err)
			}
			if response != "done" {
				t.Errorf("response: got %q, want %q", response, "done")
			}

			select {
			case body := <-requestBodies:
				var got map[string]string
				if err := json.Unmarshal(body, &got); err != nil {
					t.Fatalf("webhook body is not valid JSON (%q): %v", body, err)
				}
				if len(got) != len(test.want) {
					t.Errorf("webhook body has %d fields, want %d: %s", len(got), len(test.want), body)
				}
				for key, want := range test.want {
					if got[key] != want {
						t.Errorf("webhook body field %q: got %q, want %q", key, got[key], want)
					}
				}
			default:
				t.Fatal("the webhook received no request body")
			}
		})
	}
}
