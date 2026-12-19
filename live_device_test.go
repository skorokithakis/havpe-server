package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"havpe-server/api"

	"google.golang.org/protobuf/proto"
)

type safeBuffer struct {
	mutex  sync.Mutex
	buffer bytes.Buffer
}

func (buffer *safeBuffer) Write(p []byte) (int, error) {
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	return buffer.buffer.Write(p)
}

func (buffer *safeBuffer) snapshot() []byte {
	buffer.mutex.Lock()
	defer buffer.mutex.Unlock()
	return append([]byte(nil), buffer.buffer.Bytes()...)
}

type capturedFrame struct {
	messageType uint32
	data        []byte
}

func capturedFrames(t *testing.T, data []byte) []capturedFrame {
	t.Helper()
	reader := bufio.NewReader(bytes.NewReader(data))
	var frames []capturedFrame
	for {
		messageType, body, err := ReadFrame(reader)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return frames
			}
			t.Fatalf("ReadFrame: %v", err)
		}
		frames = append(frames, capturedFrame{messageType: messageType, data: body})
	}
}

func capturedEvents(t *testing.T, data []byte) []*api.VoiceAssistantEventResponse {
	t.Helper()
	var events []*api.VoiceAssistantEventResponse
	for _, frame := range capturedFrames(t, data) {
		if frame.messageType != messageTypeVoiceAssistantEventResponse {
			continue
		}
		event := &api.VoiceAssistantEventResponse{}
		if err := proto.Unmarshal(frame.data, event); err != nil {
			t.Fatalf("unmarshal VoiceAssistantEventResponse: %v", err)
		}
		events = append(events, event)
	}
	return events
}

func eventData(event *api.VoiceAssistantEventResponse, name string) string {
	for _, data := range event.GetData() {
		if data.GetName() == name {
			return data.GetValue()
		}
	}
	return ""
}

func waitForCapturedEvent(t *testing.T, buffer *safeBuffer, want api.VoiceAssistantEvent, timeout time.Duration) []*api.VoiceAssistantEventResponse {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		events := capturedEvents(t, buffer.snapshot())
		for _, event := range events {
			if event.GetEventType() == want {
				return events
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for event %s", want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func startLiveHandlerSession(t *testing.T, tools bool, baseURL string) (*connectionState, *pipelineState, *safeBuffer, *fakeGeminiLiveServer, *liveRun) {
	t.Helper()
	backend := &chatBackend{
		Name:   "gemini-live",
		Live:   true,
		APIKey: "live-secret-key",
		Model:  "gemini-live-1",
		Tools:  tools,
	}
	fakeLive := startFakeGeminiLiveServer(t, backend.APIKey)
	backend.BaseURL = fakeLive.wsURL()
	if baseURL == "" {
		baseURL = "http://127.0.0.1:8085"
	}
	connection := &connectionState{
		deviceName:                 "kitchen",
		backend:                    backend,
		baseURL:                    baseURL,
		voiceAssistantFeatureFlags: uint32(api.VoiceAssistantFeature_VOICE_ASSISTANT_FEATURE_LIVE_SESSION),
	}
	pipeline := &pipelineState{}
	writer := &safeBuffer{}
	t.Cleanup(func() {
		connection.cleanupActiveLive()
		if pipeline.live != nil {
			pipeline.live.cleanup()
			select {
			case <-pipeline.live.session.done():
			case <-time.After(2 * time.Second):
				t.Errorf("live session did not stop during cleanup")
			}
		}
	})

	requestData, err := proto.Marshal(&api.VoiceAssistantRequest{Start: true, WakeWordPhrase: "okay nabu"})
	if err != nil {
		t.Fatalf("marshal VoiceAssistantRequest: %v", err)
	}
	if err := handleVoiceAssistantRequest(writer, requestData, pipeline, connection); err != nil {
		t.Fatalf("handleVoiceAssistantRequest: %v", err)
	}
	if pipeline.live == nil {
		t.Fatal("live request did not create a live run")
	}
	fakeLive.waitSetup(t)
	fakeLive.waitConn(t)
	return connection, pipeline, writer, fakeLive, pipeline.live
}

func TestHandleConnection_rejectsUnsupportedLiveDevice(t *testing.T) {
	originalBackends := activeBackends
	t.Cleanup(func() { activeBackends = originalBackends })
	activeBackends = &backendsConfig{
		Default: &chatBackend{
			Name:    "gemini-live",
			Live:    true,
			APIKey:  "key",
			Model:   "gemini-live-1",
			BaseURL: "ws://127.0.0.1:1",
		},
	}

	err := handleConnection(serveFakeDeviceWithFeatures(t, "kitchen", 0), "127.0.0.1", "127.0.0.1", nil)
	if err == nil {
		t.Fatal("expected an unsupported Live device to be rejected")
	}
	for _, want := range []string{"kitchen", "Gemini Live", "does not support live sessions", "256"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %q", err, want)
		}
	}
}

func TestHandleVoiceAssistantRequest_liveStartsSessionWithLiveURL(t *testing.T) {
	connection, pipeline, writer, _, run := startLiveHandlerSession(t, false, "http://192.0.2.10:8085")
	_ = connection

	frames := capturedFrames(t, writer.snapshot())
	var response *api.VoiceAssistantResponse
	for _, frame := range frames {
		if frame.messageType != messageTypeVoiceAssistantResponse && frame.messageType != messageTypeVoiceAssistantEventResponse {
			t.Errorf("unexpected device message type %d during Live start", frame.messageType)
		}
		if frame.messageType != messageTypeVoiceAssistantResponse {
			continue
		}
		response = &api.VoiceAssistantResponse{}
		if err := proto.Unmarshal(frame.data, response); err != nil {
			t.Fatalf("unmarshal VoiceAssistantResponse: %v", err)
		}
	}
	if response == nil || response.GetPort() != 0 {
		t.Fatalf("VoiceAssistantResponse: got %+v, want port 0", response)
	}

	events := capturedEvents(t, writer.snapshot())
	var runStart *api.VoiceAssistantEventResponse
	for _, event := range events {
		if event.GetEventType() == api.VoiceAssistantEvent_VOICE_ASSISTANT_STT_START {
			t.Error("Live session should not send STT_START")
		}
		if event.GetEventType() == api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_START {
			runStart = event
		}
	}
	if runStart == nil {
		t.Fatal("no RUN_START event sent")
	}
	if live := eventData(runStart, "live"); live != "1" {
		t.Errorf("RUN_START live: got %q, want 1", live)
	}
	playbackURL := eventData(runStart, "url")
	parsed, err := url.Parse(playbackURL)
	if err != nil {
		t.Fatalf("parse RUN_START url %q: %v", playbackURL, err)
	}
	if parsed.Scheme != "http" || parsed.Host != "192.0.2.10:8085" || !strings.HasPrefix(parsed.Path, "/live/") || !strings.HasSuffix(parsed.Path, ".wav") {
		t.Errorf("RUN_START url: got %q", playbackURL)
	}
	token := strings.TrimSuffix(strings.TrimPrefix(parsed.Path, "/live/"), ".wav")
	if len(token) != 32 {
		t.Errorf("live token length: got %d (%q), want 32", len(token), token)
	}
	if token != run.token {
		t.Errorf("live token in URL %q does not match run token %q", token, run.token)
	}
	if pipeline.live != run {
		t.Error("pipeline.live is not the started live run")
	}
}

func TestHandleVoiceAssistantAudio_liveUsesData2AndStopsAfterEnd(t *testing.T) {
	connection, pipeline, writer, fakeLive, run := startLiveHandlerSession(t, false, "")
	audioWithBoth, err := proto.Marshal(&api.VoiceAssistantAudio{
		Data:  []byte("primary-data"),
		Data2: []byte("secondary-data"),
	})
	if err != nil {
		t.Fatalf("marshal VoiceAssistantAudio: %v", err)
	}
	if err := handleVoiceAssistantAudio(writer, audioWithBoth, pipeline, connection, "", "", ""); err != nil {
		t.Fatalf("handleVoiceAssistantAudio: %v", err)
	}
	message := fakeLive.waitClientMessage(t)
	audioBlob := message["realtimeInput"].(map[string]any)["audio"].(map[string]any)
	decoded, err := base64.StdEncoding.DecodeString(audioBlob["data"].(string))
	if err != nil {
		t.Fatalf("decode forwarded audio: %v", err)
	}
	if string(decoded) != "secondary-data" {
		t.Errorf("forwarded audio: got %q, want secondary-data", decoded)
	}
	if audioBlob["mimeType"] != "audio/pcm;rate=16000" {
		t.Errorf("forwarded mimeType: got %v", audioBlob["mimeType"])
	}

	audioPrimaryOnly, err := proto.Marshal(&api.VoiceAssistantAudio{Data: []byte("fallback-data")})
	if err != nil {
		t.Fatalf("marshal VoiceAssistantAudio: %v", err)
	}
	if err := handleVoiceAssistantAudio(writer, audioPrimaryOnly, pipeline, connection, "", "", ""); err != nil {
		t.Fatalf("handleVoiceAssistantAudio fallback: %v", err)
	}
	message = fakeLive.waitClientMessage(t)
	audioBlob = message["realtimeInput"].(map[string]any)["audio"].(map[string]any)
	decoded, err = base64.StdEncoding.DecodeString(audioBlob["data"].(string))
	if err != nil {
		t.Fatalf("decode fallback audio: %v", err)
	}
	if string(decoded) != "fallback-data" {
		t.Errorf("fallback audio: got %q, want fallback-data", decoded)
	}

	connection.cleanupActiveLive()
	waitSessionDone(t, run.session, 2*time.Second)
	if err := handleVoiceAssistantAudio(writer, audioWithBoth, pipeline, connection, "", "", ""); err != nil {
		t.Fatalf("handleVoiceAssistantAudio after end: %v", err)
	}
	select {
	case message := <-fakeLive.clientMessages:
		t.Errorf("audio was forwarded after session end: %v", message)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestHandleVoiceAssistantRequest_liveReplacementIsUniqueAndNoStaleRunEnd(t *testing.T) {
	connection, pipeline, writer, fakeLive, runA := startLiveHandlerSession(t, false, "")
	oldToken := runA.token
	oldURL := runA.url
	oldSession := runA.session

	requestData, err := proto.Marshal(&api.VoiceAssistantRequest{Start: true, WakeWordPhrase: "okay nabu"})
	if err != nil {
		t.Fatalf("marshal VoiceAssistantRequest: %v", err)
	}
	if err := handleVoiceAssistantRequest(writer, requestData, pipeline, connection); err != nil {
		t.Fatalf("handleVoiceAssistantRequest replacement: %v", err)
	}
	runB := pipeline.live
	if runB == nil || runB == runA {
		t.Fatal("replacement did not create a new live run")
	}
	fakeLive.waitSetup(t)
	fakeLive.waitConn(t)

	if runB.token == oldToken || runB.url == oldURL {
		t.Errorf("replacement reused playback URL/token: old=%q new=%q", oldURL, runB.url)
	}
	select {
	case <-oldSession.done():
	default:
		t.Error("replaced live session was not stopped")
	}
	livePlaybackStreamsMutex.Lock()
	_, oldTokenStillRegistered := livePlaybackStreams[oldToken]
	_, newTokenRegistered := livePlaybackStreams[runB.token]
	livePlaybackStreamsMutex.Unlock()
	if oldTokenStillRegistered {
		t.Error("replaced live session token is still registered")
	}
	if !newTokenRegistered {
		t.Error("new live session token is not registered")
	}

	events := capturedEvents(t, writer.snapshot())
	runStarts := 0
	runEnds := 0
	for _, event := range events {
		switch event.GetEventType() {
		case api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_START:
			runStarts++
		case api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_END:
			runEnds++
		}
	}
	if runStarts != 2 {
		t.Errorf("RUN_START events: got %d, want 2", runStarts)
	}
	if runEnds != 0 {
		t.Errorf("RUN_END events during replacement: got %d, want 0", runEnds)
	}
}

func TestLiveRunStaleRunEndPrevented(t *testing.T) {
	connection := &connectionState{}
	writer := &safeBuffer{}
	runA := &liveRun{connection: connection, writer: writer, deviceName: "kitchen"}
	runB := &liveRun{connection: connection, writer: writer, deviceName: "kitchen"}
	connection.activeLive = runB

	runA.end(true, "")
	if len(writer.snapshot()) != 0 {
		t.Fatalf("superseded run sent frames: %x", writer.snapshot())
	}
	runB.end(true, "")
	events := capturedEvents(t, writer.snapshot())
	if len(events) != 1 || events[0].GetEventType() != api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_END {
		t.Errorf("active run end events: got %v, want one RUN_END", events)
	}
}

func TestLiveSessionErrorSendsSanitizedErrorAndRunEnd(t *testing.T) {
	secret := "super-secret-live-key"
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		http.Error(writer, "unauthorized", http.StatusUnauthorized)
	}))
	defer server.Close()

	backend := &chatBackend{
		Name:    "gemini-live",
		Live:    true,
		APIKey:  secret,
		Model:   "gemini-live-1",
		BaseURL: strings.Replace(server.URL, "http://", "ws://", 1),
	}
	connection := &connectionState{
		deviceName:                 "kitchen",
		backend:                    backend,
		baseURL:                    "http://127.0.0.1:8085",
		voiceAssistantFeatureFlags: uint32(api.VoiceAssistantFeature_VOICE_ASSISTANT_FEATURE_LIVE_SESSION),
	}
	pipeline := &pipelineState{}
	writer := &safeBuffer{}
	defer func() {
		connection.cleanupActiveLive()
		if pipeline.live != nil {
			pipeline.live.cleanup()
		}
	}()

	requestData, err := proto.Marshal(&api.VoiceAssistantRequest{Start: true, WakeWordPhrase: "okay nabu"})
	if err != nil {
		t.Fatalf("marshal VoiceAssistantRequest: %v", err)
	}
	if err := handleVoiceAssistantRequest(writer, requestData, pipeline, connection); err != nil {
		t.Fatalf("handleVoiceAssistantRequest: %v", err)
	}
	events := waitForCapturedEvent(t, writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_END, 2*time.Second)
	var errorEvent *api.VoiceAssistantEventResponse
	for _, event := range events {
		if event.GetEventType() == api.VoiceAssistantEvent_VOICE_ASSISTANT_ERROR {
			errorEvent = event
		}
	}
	if errorEvent == nil {
		t.Fatal("Gemini error did not send an ERROR event")
	}
	if code := eventData(errorEvent, "code"); code != "live-session-error" {
		t.Errorf("ERROR code: got %q, want live-session-error", code)
	}
	message := eventData(errorEvent, "message")
	if message == "" {
		t.Error("ERROR message is empty")
	}
	if strings.Contains(message, secret) {
		t.Errorf("ERROR message leaked the API key: %q", message)
	}
	if pipeline.live == nil {
		t.Fatal("pipeline.live is nil after error")
	}
	waitSessionDone(t, pipeline.live.session, 2*time.Second)
	if pipeline.live.session.err() == nil {
		t.Error("expected the live session error to be retained")
	}
	if strings.Contains(pipeline.live.session.err().Error(), secret) {
		t.Errorf("session error leaked the API key: %v", pipeline.live.session.err())
	}
	livePlaybackStreamsMutex.Lock()
	_, stillRegistered := livePlaybackStreams[pipeline.live.token]
	livePlaybackStreamsMutex.Unlock()
	if stillRegistered {
		t.Error("failed live session token is still registered")
	}
}

func TestLiveRunPlaybackNeverFetchedCleansUp(t *testing.T) {
	originalTimeout := livePlaybackFetchTimeout
	t.Cleanup(func() { livePlaybackFetchTimeout = originalTimeout })
	livePlaybackFetchTimeout = 80 * time.Millisecond

	_, pipeline, writer, _, run := startLiveHandlerSession(t, false, "")
	token := run.token
	waitForCapturedEvent(t, writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_END, 2*time.Second)
	waitSessionDone(t, run.session, 2*time.Second)
	livePlaybackStreamsMutex.Lock()
	_, stillRegistered := livePlaybackStreams[token]
	livePlaybackStreamsMutex.Unlock()
	if stillRegistered {
		t.Error("never-fetched playback token is still registered")
	}
	if pipeline.live != run {
		t.Error("pipeline.live changed unexpectedly")
	}
}

func TestLivePlaybackDisconnectStopsRun(t *testing.T) {
	playbackMux := http.NewServeMux()
	playbackMux.HandleFunc("/live/{file}", handleLiveAudio)
	playbackServer := httptest.NewServer(playbackMux)
	t.Cleanup(playbackServer.Close)

	_, pipeline, writer, _, run := startLiveHandlerSession(t, false, playbackServer.URL)
	events := capturedEvents(t, writer.snapshot())
	var runStart *api.VoiceAssistantEventResponse
	for _, event := range events {
		if event.GetEventType() == api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_START {
			runStart = event
		}
	}
	if runStart == nil {
		t.Fatal("no RUN_START event")
	}
	liveURL := eventData(runStart, "url")
	ctx, cancel := context.WithCancel(context.Background())
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, liveURL, nil)
	if err != nil {
		t.Fatalf("create live playback request: %v", err)
	}
	response, err := playbackServer.Client().Do(request)
	if err != nil {
		t.Fatalf("GET live playback: %v", err)
	}
	header := make([]byte, 44)
	if _, err := io.ReadFull(response.Body, header); err != nil {
		response.Body.Close()
		t.Fatalf("read live WAV header: %v", err)
	}
	cancel()
	response.Body.Close()

	waitForCapturedEvent(t, writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_END, 2*time.Second)
	waitSessionDone(t, run.session, 2*time.Second)
	livePlaybackStreamsMutex.Lock()
	_, stillRegistered := livePlaybackStreams[run.token]
	livePlaybackStreamsMutex.Unlock()
	if stillRegistered {
		t.Error("playback token is still registered after disconnect")
	}
	if pipeline.live != run {
		t.Error("pipeline.live changed unexpectedly")
	}
}

func modelTurnMessage(audio []byte) map[string]any {
	return map[string]any{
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
	}
}

func TestLivePlaybackStreamServesWAVAndClearsPartialChunkOnInterruption(t *testing.T) {
	session, _, conn, _, _ := startTestLiveSession(t, false, 5*time.Second, 8)
	stream := newLivePlaybackStream(session, "kitchen", nil, nil)
	stream.paceInterval = 200 * time.Millisecond
	token, err := registerLivePlaybackStream(stream)
	if err != nil {
		t.Fatalf("registerLivePlaybackStream: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/live/{file}", handleLiveAudio)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	t.Cleanup(func() { stream.close() })

	playbackURL := server.URL + "/live/" + token + ".wav"
	response, err := server.Client().Get(playbackURL)
	if err != nil {
		t.Fatalf("GET live playback: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET live playback: status %d, want 200", response.StatusCode)
	}
	if got := response.Header.Get("Content-Type"); got != "audio/wav" {
		t.Errorf("Content-Type: got %q, want audio/wav", got)
	}

	header := make([]byte, 44)
	if _, err := io.ReadFull(response.Body, header); err != nil {
		t.Fatalf("read WAV header: %v", err)
	}
	if string(header[0:4]) != "RIFF" || string(header[8:12]) != "WAVE" || string(header[12:16]) != "fmt " {
		t.Fatalf("unexpected WAV header tags: %q", header[:16])
	}
	if got := binary.LittleEndian.Uint16(header[20:22]); got != 1 {
		t.Errorf("WAV format: got %d, want PCM 1", got)
	}
	if got := binary.LittleEndian.Uint16(header[22:24]); got != 1 {
		t.Errorf("WAV channels: got %d, want 1", got)
	}
	if got := binary.LittleEndian.Uint32(header[24:28]); got != 24000 {
		t.Errorf("WAV sample rate: got %d, want 24000", got)
	}
	if got := binary.LittleEndian.Uint16(header[34:36]); got != 16 {
		t.Errorf("WAV bits per sample: got %d, want 16", got)
	}
	if got := binary.LittleEndian.Uint32(header[40:44]); got != 0xFFFFFFFF {
		t.Errorf("WAV data size: got %#x, want 0xffffffff streaming sentinel", got)
	}

	second, err := server.Client().Get(playbackURL)
	if err != nil {
		t.Fatalf("second GET live playback: %v", err)
	}
	second.Body.Close()
	if second.StatusCode != http.StatusNotFound {
		t.Errorf("second fetch status: got %d, want 404", second.StatusCode)
	}

	const bytesPerInterval = 24000 * 2 / 5 // 200 ms
	buffer := make([]byte, bytesPerInterval)
	assertAllBytes := func(want byte, label string) {
		t.Helper()
		if _, err := io.ReadFull(response.Body, buffer); err != nil {
			t.Fatalf("read %s: %v", label, err)
		}
		for index, value := range buffer {
			if value != want {
				t.Fatalf("%s byte %d: got %#x, want %#x", label, index, value, want)
			}
		}
	}

	assertAllBytes(0, "initial silence")
	audioChunk := bytes.Repeat([]byte{0xAA}, bytesPerInterval*2)
	writeFakeServerMessage(t, conn, modelTurnMessage(audioChunk))
	time.Sleep(20 * time.Millisecond)
	assertAllBytes(0xAA, "first model audio interval")
	writeFakeServerMessage(t, conn, map[string]any{
		"serverContent": map[string]any{"interrupted": true},
	})
	time.Sleep(20 * time.Millisecond)
	assertAllBytes(0, "silence after interruption")
	nextChunk := bytes.Repeat([]byte{0xBB}, bytesPerInterval)
	writeFakeServerMessage(t, conn, modelTurnMessage(nextChunk))
	time.Sleep(20 * time.Millisecond)
	assertAllBytes(0xBB, "audio after interruption")
}

func TestNextLivePaceDeadlineDoesNotCatchUp(t *testing.T) {
	interval := 20 * time.Millisecond
	start := time.Unix(100, 0)
	if got := nextLivePaceDeadline(start, start.Add(5*time.Millisecond), interval); !got.Equal(start.Add(interval)) {
		t.Errorf("on-time deadline: got %v, want %v", got, start.Add(interval))
	}
	slipped := start.Add(15 * time.Millisecond)
	if got := nextLivePaceDeadline(start, slipped, interval); !got.Equal(slipped.Add(interval)) {
		t.Errorf("slipped deadline: got %v, want %v", got, slipped.Add(interval))
	}
	now := start.Add(105 * time.Millisecond)
	if got := nextLivePaceDeadline(start, now, interval); !got.Equal(now.Add(interval)) {
		t.Errorf("late deadline: got %v, want %v", got, now.Add(interval))
	}
}

func TestHandleVoiceAssistantRequest_liveDeviceStopAndTrailingCancel(t *testing.T) {
	t.Run("device stop sends one RUN_END and cleans up", func(t *testing.T) {
		connection, pipeline, writer, _, run := startLiveHandlerSession(t, false, "")
		requestData, err := proto.Marshal(&api.VoiceAssistantRequest{Start: false, WakeWordPhrase: "okay nabu"})
		if err != nil {
			t.Fatalf("marshal VoiceAssistantRequest: %v", err)
		}
		if err := handleVoiceAssistantRequest(writer, requestData, pipeline, connection); err != nil {
			t.Fatalf("handleVoiceAssistantRequest start=false: %v", err)
		}
		if pipeline.live != nil {
			t.Error("pipeline.live should be cleared after device stop")
		}
		events := capturedEvents(t, writer.snapshot())
		runEnds := 0
		for _, event := range events {
			if event.GetEventType() == api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_END {
				runEnds++
			}
		}
		if runEnds != 1 {
			t.Errorf("RUN_END events after device stop: got %d, want 1", runEnds)
		}
		waitSessionDone(t, run.session, 2*time.Second)
		livePlaybackStreamsMutex.Lock()
		_, stillRegistered := livePlaybackStreams[run.token]
		livePlaybackStreamsMutex.Unlock()
		if stillRegistered {
			t.Error("live token still registered after device stop")
		}
	})

	t.Run("trailing cancel after server end sends no duplicate RUN_END", func(t *testing.T) {
		connection, pipeline, writer, _, run := startLiveHandlerSession(t, false, "")
		run.session.stop()
		waitForCapturedEvent(t, writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_END, 2*time.Second)
		waitSessionDone(t, run.session, 2*time.Second)

		requestData, err := proto.Marshal(&api.VoiceAssistantRequest{Start: false, WakeWordPhrase: "okay nabu"})
		if err != nil {
			t.Fatalf("marshal VoiceAssistantRequest: %v", err)
		}
		if err := handleVoiceAssistantRequest(writer, requestData, pipeline, connection); err != nil {
			t.Fatalf("handleVoiceAssistantRequest trailing start=false: %v", err)
		}
		if pipeline.live != nil {
			t.Error("pipeline.live should be cleared after trailing cancel")
		}
		events := capturedEvents(t, writer.snapshot())
		runEnds := 0
		for _, event := range events {
			if event.GetEventType() == api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_END {
				runEnds++
			}
		}
		if runEnds != 1 {
			t.Errorf("RUN_END events after trailing cancel: got %d, want 1", runEnds)
		}
	})
}

func TestHandleVoiceAssistantRequest_liveRejectsEmptyWakePhrase(t *testing.T) {
	backend := &chatBackend{
		Name:   "gemini-live",
		Live:   true,
		APIKey: "live-secret-key",
		Model:  "gemini-live-1",
	}
	fakeLive := startFakeGeminiLiveServer(t, backend.APIKey)
	backend.BaseURL = fakeLive.wsURL()
	connection := &connectionState{
		deviceName:                 "kitchen",
		backend:                    backend,
		baseURL:                    "http://127.0.0.1:8085",
		voiceAssistantFeatureFlags: uint32(api.VoiceAssistantFeature_VOICE_ASSISTANT_FEATURE_LIVE_SESSION),
	}
	pipeline := &pipelineState{}
	writer := &safeBuffer{}

	for _, phrase := range []string{"", "   "} {
		requestData, err := proto.Marshal(&api.VoiceAssistantRequest{Start: true, WakeWordPhrase: phrase})
		if err != nil {
			t.Fatalf("marshal VoiceAssistantRequest: %v", err)
		}
		if err := handleVoiceAssistantRequest(writer, requestData, pipeline, connection); err != nil {
			t.Fatalf("handleVoiceAssistantRequest(%q): %v", phrase, err)
		}
	}
	if pipeline.live != nil {
		t.Error("empty wake phrase opened a live run")
	}
	connection.liveMutex.Lock()
	active := connection.activeLive
	connection.liveMutex.Unlock()
	if active != nil {
		t.Error("empty wake phrase set activeLive")
	}
	select {
	case setup := <-fakeLive.setups:
		t.Fatalf("empty wake phrase opened a Gemini Live session: %v", setup)
	default:
	}
	events := capturedEvents(t, writer.snapshot())
	runStarts := 0
	runEnds := 0
	for _, event := range events {
		switch event.GetEventType() {
		case api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_START:
			runStarts++
		case api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_END:
			runEnds++
		}
	}
	if runStarts != 0 {
		t.Errorf("RUN_START events for rejected wake phrase: got %d, want 0", runStarts)
	}
	if runEnds != 2 {
		t.Errorf("RUN_END events for two rejected wake phrases: got %d, want 2", runEnds)
	}
}

func TestLiveRunClosingConnectionSuppressesStaleEvents(t *testing.T) {
	connection := &connectionState{connectionClosing: true}
	writer := &safeBuffer{}
	run := &liveRun{connection: connection, writer: writer, deviceName: "kitchen"}
	connection.activeLive = run
	run.end(true, "boom")
	if len(writer.snapshot()) != 0 {
		t.Fatalf("closing connection received stale events: %x", writer.snapshot())
	}
	connection.liveMutex.Lock()
	active := connection.activeLive
	connection.liveMutex.Unlock()
	if active != nil {
		t.Error("run was not detached while closing")
	}
}

func TestLivePlaybackIdleIncludesDrainTime(t *testing.T) {
	stream := &livePlaybackStream{paceInterval: 20 * time.Millisecond}
	stream.lastAudioWrite.Store(time.Now().Add(-(stream.paceInterval + livePlaybackDrainTime/2)).UnixNano())
	if stream.idle() {
		t.Error("playback reported idle while the drain time was still running")
	}
	stream.lastAudioWrite.Store(time.Now().Add(-(stream.paceInterval + livePlaybackDrainTime + 10*time.Millisecond)).UnixNano())
	if !stream.idle() {
		t.Error("playback did not report idle after the drain time")
	}
}

type failingResponseWriter struct {
	header http.Header
}

func (writer *failingResponseWriter) Header() http.Header {
	if writer.header == nil {
		writer.header = make(http.Header)
	}
	return writer.header
}
func (writer *failingResponseWriter) WriteHeader(_ int) {}
func (writer *failingResponseWriter) Write([]byte) (int, error) {
	return 0, errors.New("write failed")
}

func TestLivePlaybackFailedWriteDoesNotStartIdleTimer(t *testing.T) {
	session, _, conn, _, _ := startTestLiveSession(t, false, 5*time.Second, 8)
	audio := []byte{0x01, 0x02}
	writeFakeServerMessage(t, conn, modelTurnMessage(audio))
	waitForQueueLength(t, session, 1, 2*time.Second)
	stream := newLivePlaybackStream(session, "kitchen", nil, nil)
	stream.paceInterval = 10 * time.Millisecond
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://example/live/test.wav", nil)
	if err != nil {
		t.Fatalf("create request: %v", err)
	}
	stream.serve(&failingResponseWriter{}, request, nil)
	if got := stream.lastAudioWrite.Load(); got != 0 {
		t.Errorf("failed speech write recorded a successful write timestamp: %d", got)
	}
}

type deadlineRecordingConn struct {
	net.Conn
	deadline time.Time
}

func (conn *deadlineRecordingConn) SetWriteDeadline(deadline time.Time) error {
	conn.deadline = deadline
	return nil
}

func (conn *deadlineRecordingConn) Write(p []byte) (int, error) {
	return len(p), nil
}

func TestLockedWriterSetsWriteDeadline(t *testing.T) {
	conn := &deadlineRecordingConn{}
	writer := &lockedWriter{conn: conn}
	if _, err := writer.Write([]byte{1}); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if conn.deadline.IsZero() {
		t.Fatal("Write did not set a write deadline")
	}
	remaining := time.Until(conn.deadline)
	if remaining > writeDeadline+time.Second || remaining < writeDeadline-time.Second {
		t.Errorf("write deadline is %v from now, want about %v", remaining, writeDeadline)
	}
}

type blockingWriter struct {
	started   chan struct{}
	release   chan struct{}
	startOnce sync.Once
	mutex     sync.Mutex
	buffer    bytes.Buffer
}

func (writer *blockingWriter) Write(p []byte) (int, error) {
	writer.startOnce.Do(func() { close(writer.started) })
	<-writer.release
	writer.mutex.Lock()
	defer writer.mutex.Unlock()
	return writer.buffer.Write(p)
}

func (writer *blockingWriter) snapshot() []byte {
	writer.mutex.Lock()
	defer writer.mutex.Unlock()
	return append([]byte(nil), writer.buffer.Bytes()...)
}

func TestLiveRunEndCancelsResourcesBeforeBlockedWrite(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	session := &liveSession{
		config: liveSessionConfig{
			backend:    &chatBackend{Name: "live", APIKey: "key"},
			deviceName: "kitchen",
		},
		ctx:          ctx,
		cancel:       cancel,
		doneChannel:  make(chan struct{}),
		audioOut:     make(chan []byte, 1),
		interruptCh:  make(chan struct{}, 1),
		lastActivity: time.Now(),
		toolCalls:    make(map[string]*pendingLiveToolCall),
	}
	playback := newLivePlaybackStream(session, "kitchen", nil, nil)
	connection := &connectionState{}
	writer := &blockingWriter{started: make(chan struct{}), release: make(chan struct{})}
	run := &liveRun{
		connection: connection,
		writer:     writer,
		deviceName: "kitchen",
		session:    session,
		playback:   playback,
	}
	connection.activeLive = run

	var releaseOnce sync.Once
	releaseWriter := func() { releaseOnce.Do(func() { close(writer.release) }) }
	t.Cleanup(releaseWriter)

	endDone := make(chan struct{})
	go func() {
		run.end(true, "")
		close(endDone)
	}()

	select {
	case <-writer.started:
	case <-time.After(2 * time.Second):
		t.Fatal("terminal write did not start")
	}
	select {
	case <-session.done():
	case <-time.After(2 * time.Second):
		t.Fatal("session was not stopped before the blocked terminal write")
	}
	select {
	case <-playback.stop:
	case <-time.After(2 * time.Second):
		t.Fatal("playback was not closed before the blocked terminal write")
	}

	detached := make(chan *liveRun, 1)
	go func() { detached <- connection.detachActiveLive() }()
	select {
	case <-detached:
		t.Error("replacement could interleave while terminal write was blocked")
	case <-time.After(50 * time.Millisecond):
	}

	releaseWriter()
	select {
	case <-endDone:
	case <-time.After(2 * time.Second):
		t.Fatal("run.end did not finish after releasing the writer")
	}
	select {
	case <-detached:
	case <-time.After(2 * time.Second):
		t.Fatal("detach did not complete after the terminal write finished")
	}
	events := capturedEvents(t, writer.snapshot())
	if len(events) != 1 || events[0].GetEventType() != api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_END {
		t.Errorf("terminal events: got %v, want one RUN_END", events)
	}
}
