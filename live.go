package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// geminiLiveEndpoint is Google AI Studio's raw BidiGenerateContent WebSocket endpoint.
// The Live API currently requires v1beta even when the model is generally available.
const geminiLiveEndpoint = "wss://generativelanguage.googleapis.com/ws/google.ai.generativelanguage.v1beta.GenerativeService.BidiGenerateContent"

const (
	liveIdleTimeout        = 5 * time.Second
	liveHandshakeTimeout   = 10 * time.Second
	liveSetupTimeout       = 10 * time.Second
	liveWriteTimeout       = 10 * time.Second
	livePlaybackQueueSize  = 1024
	liveInputQueueSize     = 2048
	liveAudioInputMimeType = "audio/pcm;rate=16000"
)

var errLiveSessionClosed = errors.New("live session is closed")

// liveHomeToolTimeout bounds one asynchronous home tool action. A test may shorten it.
var liveHomeToolTimeout = 10 * time.Second

// liveEndReason says why a Live session stopped. Integration only needs to know that
// the session ended, but logging and tests distinguish the causes.
type liveEndReason int

const (
	liveEndReasonUnknown liveEndReason = iota
	liveEndReasonStopped
	liveEndReasonIdle
	liveEndReasonEndConversation
	liveEndReasonError
)

func (reason liveEndReason) String() string {
	switch reason {
	case liveEndReasonStopped:
		return "stopped"
	case liveEndReasonIdle:
		return "idle timeout"
	case liveEndReasonEndConversation:
		return "end conversation"
	case liveEndReasonError:
		return "error"
	default:
		return "unknown"
	}
}

type liveSessionConfig struct {
	backend           *chatBackend
	deviceName        string
	idleTimeout       time.Duration
	playbackQueueSize int
	inputQueueSize    int
}

type liveSession struct {
	config      liveSessionConfig
	endpoint    string
	ctx         context.Context
	cancel      context.CancelFunc
	doneChannel chan struct{}
	audioOut    chan []byte
	inputQueue  chan []byte
	interruptCh chan struct{}

	stateMutex             sync.Mutex
	ended                  bool
	endReasonValue         liveEndReason
	endError               error
	userSpeaking           bool
	idleActive             bool
	lastActivity           time.Time
	playbackIdle           func() bool
	discardPlaybackTurn    bool
	playbackOverflowLogged bool

	finishOnce    sync.Once
	writeMutex    sync.Mutex
	connMutex     sync.Mutex
	conn          *websocket.Conn
	closeConnOnce sync.Once

	toolCallsMutex sync.Mutex
	toolCalls      map[string]*pendingLiveToolCall
}

// pendingLiveToolCall is one asynchronous home tool call. It is kept by Gemini's
// function call id so toolCallCancellation can stop it before or while it runs.
type pendingLiveToolCall struct {
	ctx       context.Context
	cancel    context.CancelFunc
	mutex     sync.Mutex
	cancelled bool
}

func (pending *pendingLiveToolCall) markCancelled() {
	pending.mutex.Lock()
	pending.cancelled = true
	pending.mutex.Unlock()
	pending.cancel()
}

func (pending *pendingLiveToolCall) isCancelled() bool {
	pending.mutex.Lock()
	defer pending.mutex.Unlock()
	return pending.cancelled
}

// newLiveSession starts a Gemini Live BidiGenerateContent session for one device.
// The connection is established in the background, so callers can already feed audio
// chunks before the handshake finishes; those chunks wait in a bounded input queue.
func newLiveSession(config liveSessionConfig) (*liveSession, error) {
	backend := config.backend
	if backend == nil {
		return nil, fmt.Errorf("live session requires a backend")
	}
	if !backend.Live {
		return nil, fmt.Errorf("backend %q is not a Gemini Live backend", backend.Name)
	}
	if strings.TrimSpace(backend.APIKey) == "" {
		return nil, fmt.Errorf("backend %q: Gemini Live API key is empty", backend.Name)
	}
	if strings.TrimSpace(backend.Model) == "" {
		return nil, fmt.Errorf("backend %q: model is required for Gemini Live", backend.Name)
	}
	endpoint := backend.BaseURL
	if endpoint == "" {
		endpoint = geminiLiveEndpoint
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || (parsed.Scheme != "ws" && parsed.Scheme != "wss") || parsed.Host == "" {
		return nil, fmt.Errorf("backend %q: invalid Gemini Live endpoint URL", backend.Name)
	}
	if config.idleTimeout <= 0 {
		config.idleTimeout = liveIdleTimeout
	}
	if config.playbackQueueSize <= 0 {
		config.playbackQueueSize = livePlaybackQueueSize
	}
	if config.inputQueueSize <= 0 {
		config.inputQueueSize = liveInputQueueSize
	}

	ctx, cancel := context.WithCancel(context.Background())
	session := &liveSession{
		config:       config,
		endpoint:     endpoint,
		ctx:          ctx,
		cancel:       cancel,
		doneChannel:  make(chan struct{}),
		audioOut:     make(chan []byte, config.playbackQueueSize),
		inputQueue:   make(chan []byte, config.inputQueueSize),
		interruptCh:  make(chan struct{}, 1),
		lastActivity: time.Now(),
		toolCalls:    make(map[string]*pendingLiveToolCall),
	}
	go session.run()
	return session, nil
}

// sendAudio queues a chunk of 16 kHz mono 16-bit little-endian PCM for Gemini Live.
// When the queue is full it waits for space rather than dropping speech; a stopped
// session unblocks the wait. Audio arriving after the session ends is rejected.
func (session *liveSession) sendAudio(pcm []byte) error {
	if len(pcm) == 0 {
		return nil
	}
	session.stateMutex.Lock()
	ended := session.ended
	session.stateMutex.Unlock()
	if ended || session.ctx.Err() != nil {
		return errLiveSessionClosed
	}
	chunk := append([]byte(nil), pcm...)
	select {
	case session.inputQueue <- chunk:
		return nil
	case <-session.ctx.Done():
		return errLiveSessionClosed
	}
}

// audio returns the bounded playback queue of 24 kHz mono 16-bit little-endian PCM
// chunks received from Gemini Live. On interruption the queue is cleared. The channel
// stays open when the session ends; consumers must also watch done().
func (session *liveSession) audio() <-chan []byte {
	return session.audioOut
}

// interrupted reports Gemini-side interruptions so playback consumers can drop any
// chunk they have already taken from the playback queue, including a partially consumed
// one. Notifications are coalesced.
func (session *liveSession) interrupted() <-chan struct{} {
	return session.interruptCh
}

func (session *liveSession) signalInterruption() {
	select {
	case session.interruptCh <- struct{}{}:
	default:
	}
}

// setPlaybackIdle lets the integration report whether device playback is still active
// (for example, audio buffered in its paced HTTP writer or still playing on the device).
// While it returns false, the idle timeout does not fire. When nil, playback is
// considered active only while audio() still has queued chunks.
func (session *liveSession) setPlaybackIdle(check func() bool) {
	session.stateMutex.Lock()
	session.playbackIdle = check
	session.stateMutex.Unlock()
}

// stop explicitly stops the session, clearing any queued playback and closing the
// upstream Gemini session. It is idempotent.
func (session *liveSession) stop() {
	session.finish(liveEndReasonStopped, nil)
}

// done is closed once the session has ended, whether by stop, idle timeout, the model
// ending the conversation, or an error.
func (session *liveSession) done() <-chan struct{} {
	return session.doneChannel
}

// err returns the session error after done is closed. It is nil for a clean stop, idle
// timeout, or model-requested end.
func (session *liveSession) err() error {
	session.stateMutex.Lock()
	defer session.stateMutex.Unlock()
	return session.endError
}

func (session *liveSession) endReason() liveEndReason {
	session.stateMutex.Lock()
	defer session.stateMutex.Unlock()
	return session.endReasonValue
}

func (session *liveSession) run() {
	conn, err := session.dial()
	if err != nil {
		if !session.isEnding() {
			session.finish(liveEndReasonError, err)
		}
		return
	}
	session.setConn(conn)
	defer session.shutdownConn()
	if session.isEnding() {
		return
	}
	if err := session.performSetup(conn); err != nil {
		if !session.isEnding() {
			session.finish(liveEndReasonError, err)
		}
		return
	}
	if session.isEnding() {
		return
	}
	go session.readLoop(conn)

	ticker := time.NewTicker(session.idleCheckInterval())
	defer ticker.Stop()
	for {
		select {
		case <-session.ctx.Done():
			return
		case pcm := <-session.inputQueue:
			if err := session.writeAudio(conn, pcm); err != nil {
				if !session.isEnding() {
					session.finish(liveEndReasonError, err)
				}
				return
			}
		case <-ticker.C:
			if session.idleExpired() {
				session.finish(liveEndReasonIdle, nil)
				return
			}
		}
	}
}

func (session *liveSession) dial() (*websocket.Conn, error) {
	header := http.Header{}
	// The API reference authenticates WebSocket connections with x-goog-api-key, which
	// keeps the key out of the URL and therefore out of transport errors.
	header.Set("x-goog-api-key", session.config.backend.APIKey)
	dialer := websocket.Dialer{HandshakeTimeout: liveHandshakeTimeout}
	conn, response, err := dialer.DialContext(session.ctx, session.endpoint, header)
	if err != nil {
		if response != nil && response.Body != nil {
			response.Body.Close()
		}
		return nil, fmt.Errorf("connect to Gemini Live for backend %q: %w", session.config.backend.Name, err)
	}
	return conn, nil
}

func (session *liveSession) setConn(conn *websocket.Conn) {
	session.connMutex.Lock()
	session.conn = conn
	session.connMutex.Unlock()
}

// shutdownConn closes the upstream WebSocket once, sending a normal close frame first
// when possible so Google sees a clean end rather than an abnormal disconnect.
func (session *liveSession) shutdownConn() {
	session.connMutex.Lock()
	conn := session.conn
	session.connMutex.Unlock()
	if conn == nil {
		return
	}
	session.closeConnOnce.Do(func() {
		_ = conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
			time.Now().Add(time.Second))
		_ = conn.Close()
	})
}

func (session *liveSession) isEnding() bool {
	session.stateMutex.Lock()
	defer session.stateMutex.Unlock()
	return session.ended
}

func (session *liveSession) finish(reason liveEndReason, err error) {
	session.finishOnce.Do(func() {
		if err != nil {
			err = sanitizeLiveError(err, session.config.backend.APIKey)
		}
		session.stateMutex.Lock()
		session.ended = true
		session.endReasonValue = reason
		session.endError = err
		session.clearPlaybackLocked()
		session.stateMutex.Unlock()

		session.cancel()
		session.cancelPendingToolCalls()
		session.shutdownConn()
		close(session.doneChannel)
		if err != nil {
			log.Printf("Gemini Live session ended for device %q backend %s: %s: %v",
				session.config.deviceName, session.config.backend.Name, reason, err)
		} else {
			log.Printf("Gemini Live session ended for device %q backend %s: %s",
				session.config.deviceName, session.config.backend.Name, reason)
		}
	})
}

// sanitizeLiveError removes the API key from error text in case a transport, proxy or
// server error echoes request details. It also removes the URL-escaped form.
func sanitizeLiveError(err error, apiKey string) error {
	if err == nil {
		return nil
	}
	message := err.Error()
	if apiKey != "" {
		message = strings.ReplaceAll(message, apiKey, "[redacted]")
		message = strings.ReplaceAll(message, url.QueryEscape(apiKey), "[redacted]")
	}
	return errors.New(message)
}

func (session *liveSession) clearPlaybackLocked() {
	for {
		select {
		case <-session.audioOut:
		default:
			return
		}
	}
}

func (session *liveSession) clearPlayback() {
	session.stateMutex.Lock()
	defer session.stateMutex.Unlock()
	if session.ended {
		return
	}
	session.clearPlaybackLocked()
	session.resetPlaybackTurnLocked()
}

func (session *liveSession) resetPlaybackTurnLocked() {
	session.discardPlaybackTurn = false
	session.playbackOverflowLogged = false
}

func (session *liveSession) resetPlaybackTurn() {
	session.stateMutex.Lock()
	session.resetPlaybackTurnLocked()
	session.stateMutex.Unlock()
}

// enqueuePlayback never blocks the Gemini reader. When the playback queue is full it
// discards the rest of this model turn until an interruption or turnComplete arrives,
// logging once, so interruptions and the next turn remain responsive.
func (session *liveSession) enqueuePlayback(audio []byte) {
	session.stateMutex.Lock()
	if session.ended || session.discardPlaybackTurn {
		session.stateMutex.Unlock()
		return
	}
	session.lastActivity = time.Now()
	select {
	case session.audioOut <- audio:
		session.stateMutex.Unlock()
		return
	default:
		session.discardPlaybackTurn = true
		shouldLog := !session.playbackOverflowLogged
		session.playbackOverflowLogged = true
		session.stateMutex.Unlock()
		if shouldLog {
			log.Printf("Gemini Live playback queue full for device %q, discarding rest of model turn", session.config.deviceName)
		}
	}
}

func (session *liveSession) cancelToolCalls(ids []string) {
	if len(ids) == 0 {
		return
	}
	session.toolCallsMutex.Lock()
	defer session.toolCallsMutex.Unlock()
	for _, id := range ids {
		pending := session.toolCalls[id]
		if pending == nil {
			continue
		}
		delete(session.toolCalls, id)
		pending.markCancelled()
	}
}

func (session *liveSession) cancelPendingToolCalls() {
	session.toolCallsMutex.Lock()
	pending := session.toolCalls
	session.toolCalls = make(map[string]*pendingLiveToolCall)
	session.toolCallsMutex.Unlock()
	for _, call := range pending {
		call.markCancelled()
	}
}

func (session *liveSession) removePendingToolCall(id string, pending *pendingLiveToolCall) {
	if id == "" {
		return
	}
	session.toolCallsMutex.Lock()
	if session.toolCalls[id] == pending {
		delete(session.toolCalls, id)
	}
	session.toolCallsMutex.Unlock()
}

func (session *liveSession) hasPendingToolCalls() bool {
	session.toolCallsMutex.Lock()
	defer session.toolCallsMutex.Unlock()
	return len(session.toolCalls) > 0
}

func (session *liveSession) beginPendingToolCall(id string, pending *pendingLiveToolCall) bool {
	session.toolCallsMutex.Lock()
	defer session.toolCallsMutex.Unlock()
	if id != "" && session.toolCalls[id] != pending {
		return false
	}
	pending.mutex.Lock()
	defer pending.mutex.Unlock()
	// A timed-out request still runs far enough to send its failure response; only an
	// explicit cancellation or a closed session suppresses it.
	return !pending.cancelled && session.ctx.Err() == nil
}

func (session *liveSession) touchActivity() {
	session.stateMutex.Lock()
	session.lastActivity = time.Now()
	session.stateMutex.Unlock()
}

func (session *liveSession) setUserSpeaking(speaking bool) {
	session.stateMutex.Lock()
	session.userSpeaking = speaking
	session.lastActivity = time.Now()
	session.stateMutex.Unlock()
}

func (session *liveSession) idleCheckInterval() time.Duration {
	interval := session.config.idleTimeout / 10
	if interval > time.Second {
		interval = time.Second
	}
	if interval < 10*time.Millisecond {
		interval = 10 * time.Millisecond
	}
	return interval
}

// idleExpired reports whether the session has been idle for the configured timeout.
// Continuous silent input does not count as activity, but active speech, model output
// and playback do.
func (session *liveSession) idleExpired() bool {
	session.stateMutex.Lock()
	if session.ended {
		session.stateMutex.Unlock()
		return false
	}
	userSpeaking := session.userSpeaking
	queuedAudio := len(session.audioOut) > 0
	check := session.playbackIdle
	session.stateMutex.Unlock()

	playbackActive := queuedAudio
	if !playbackActive && check != nil && !check() {
		playbackActive = true
	}
	if userSpeaking || playbackActive || session.hasPendingToolCalls() {
		session.stateMutex.Lock()
		session.lastActivity = time.Now()
		session.idleActive = true
		session.stateMutex.Unlock()
		return false
	}

	session.stateMutex.Lock()
	defer session.stateMutex.Unlock()
	if session.ended {
		return false
	}
	// Start the full idle timeout from the moment activity is first seen to have
	// stopped, not from the last periodic check while speech or playback was active.
	if session.idleActive {
		session.idleActive = false
		session.lastActivity = time.Now()
		return false
	}
	return time.Since(session.lastActivity) >= session.config.idleTimeout
}

type liveSetupEnvelope struct {
	Setup liveSetup `json:"setup"`
}

type liveSetup struct {
	Model                   string               `json:"model"`
	GenerationConfig        liveGenerationConfig `json:"generationConfig"`
	SystemInstruction       *liveContent         `json:"systemInstruction,omitempty"`
	Tools                   []liveTool           `json:"tools,omitempty"`
	InputAudioTranscription *struct{}            `json:"inputAudioTranscription,omitempty"`
}

type liveGenerationConfig struct {
	ResponseModalities []string          `json:"responseModalities"`
	SpeechConfig       *liveSpeechConfig `json:"speechConfig,omitempty"`
}

type liveSpeechConfig struct {
	VoiceConfig *liveVoiceConfig `json:"voiceConfig,omitempty"`
}

type liveVoiceConfig struct {
	PrebuiltVoiceConfig *livePrebuiltVoiceConfig `json:"prebuiltVoiceConfig,omitempty"`
}

type livePrebuiltVoiceConfig struct {
	VoiceName string `json:"voiceName,omitempty"`
}

type liveContent struct {
	Parts []liveContentPart `json:"parts"`
}

type liveContentPart struct {
	Text       string          `json:"text,omitempty"`
	InlineData *liveInlineData `json:"inlineData,omitempty"`
}

type liveInlineData struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

type liveTool struct {
	FunctionDeclarations []liveFunctionDeclaration `json:"functionDeclarations"`
}

type liveFunctionDeclaration struct {
	Name                 string              `json:"name"`
	Description          string              `json:"description"`
	ParametersJSONSchema *chatToolParameters `json:"parametersJsonSchema,omitempty"`
}

func (session *liveSession) liveToolDeclarations() []liveFunctionDeclaration {
	specs := session.liveToolSpecs()
	declarations := make([]liveFunctionDeclaration, 0, len(specs))
	for _, spec := range specs {
		declarations = append(declarations, spec.declaration())
	}
	return declarations
}

func (session *liveSession) buildSetup() liveSetup {
	backend := session.config.backend
	modelName := backend.Model
	if !strings.HasPrefix(modelName, "models/") {
		modelName = "models/" + modelName
	}
	setup := liveSetup{
		Model: modelName,
		GenerationConfig: liveGenerationConfig{
			ResponseModalities: []string{"AUDIO"},
		},
		Tools: []liveTool{{
			FunctionDeclarations: session.liveToolDeclarations(),
		}},
		InputAudioTranscription: &struct{}{},
	}
	if backend.SystemPrompt != "" {
		setup.SystemInstruction = &liveContent{Parts: []liveContentPart{{Text: backend.SystemPrompt}}}
	}
	if backend.Voice != "" {
		setup.GenerationConfig.SpeechConfig = &liveSpeechConfig{
			VoiceConfig: &liveVoiceConfig{
				PrebuiltVoiceConfig: &livePrebuiltVoiceConfig{VoiceName: backend.Voice},
			},
		}
	}
	return setup
}

func (session *liveSession) performSetup(conn *websocket.Conn) error {
	payload, err := json.Marshal(liveSetupEnvelope{Setup: session.buildSetup()})
	if err != nil {
		return fmt.Errorf("marshal Gemini Live setup: %w", err)
	}
	session.writeMutex.Lock()
	if err := conn.SetWriteDeadline(time.Now().Add(liveWriteTimeout)); err != nil {
		session.writeMutex.Unlock()
		return fmt.Errorf("set Gemini Live setup write deadline: %w", err)
	}
	err = conn.WriteMessage(websocket.TextMessage, payload)
	session.writeMutex.Unlock()
	if err != nil {
		return fmt.Errorf("send Gemini Live setup: %w", err)
	}

	if err := conn.SetReadDeadline(time.Now().Add(liveSetupTimeout)); err != nil {
		return fmt.Errorf("set Gemini Live setup read deadline: %w", err)
	}
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return fmt.Errorf("read Gemini Live setup response: %w", err)
		}
		var message liveServerMessage
		if err := json.Unmarshal(data, &message); err != nil {
			return fmt.Errorf("parse Gemini Live setup response: %w", err)
		}
		if message.SetupComplete != nil {
			if err := conn.SetReadDeadline(time.Time{}); err != nil {
				return fmt.Errorf("clear Gemini Live setup read deadline: %w", err)
			}
			// The idle timeout covers the conversation, so handshake and setup time
			// must not eat into it.
			session.touchActivity()
			return nil
		}
		if message.Error != nil {
			return fmt.Errorf("Gemini Live setup failed: %s", message.Error.Message)
		}
		if message.GoAway != nil {
			return fmt.Errorf("Gemini Live closed before setup completed")
		}
	}
}

type liveServerMessage struct {
	SetupComplete        *struct{}                 `json:"setupComplete,omitempty"`
	ServerContent        *liveServerContent        `json:"serverContent,omitempty"`
	ToolCall             *liveToolCall             `json:"toolCall,omitempty"`
	ToolCallCancellation *liveToolCallCancellation `json:"toolCallCancellation,omitempty"`
	GoAway               *liveGoAway               `json:"goAway,omitempty"`
	VoiceActivity        *liveVoiceActivity        `json:"voiceActivity,omitempty"`
	Error                *liveServerError          `json:"error,omitempty"`
}

type liveServerContent struct {
	ModelTurn                 *liveContent       `json:"modelTurn,omitempty"`
	Interrupted               bool               `json:"interrupted,omitempty"`
	TurnComplete              bool               `json:"turnComplete,omitempty"`
	GenerationComplete        bool               `json:"generationComplete,omitempty"`
	InputTranscription        *liveTranscription `json:"inputTranscription,omitempty"`
	InterimInputTranscription *liveTranscription `json:"interimInputTranscription,omitempty"`
	OutputTranscription       *liveTranscription `json:"outputTranscription,omitempty"`
}

type liveTranscription struct {
	Text string `json:"text"`
}

type liveToolCall struct {
	FunctionCalls []liveFunctionCall `json:"functionCalls"`
}

type liveFunctionCall struct {
	Name string          `json:"name"`
	ID   string          `json:"id,omitempty"`
	Args json.RawMessage `json:"args,omitempty"`
}

type liveToolCallCancellation struct {
	IDs []string `json:"ids"`
}

type liveGoAway struct {
	TimeLeft string `json:"timeLeft"`
}

type liveVoiceActivity struct {
	Type string `json:"type"`
}

type liveServerError struct {
	Message string `json:"message"`
}

type liveRealtimeAudioMessage struct {
	RealtimeInput liveRealtimeInput `json:"realtimeInput"`
}

type liveRealtimeInput struct {
	Audio liveAudioBlob `json:"audio"`
}

type liveAudioBlob struct {
	Data     string `json:"data"`
	MimeType string `json:"mimeType"`
}

type liveToolResponseMessage struct {
	ToolResponse liveToolResponse `json:"toolResponse"`
}

type liveToolResponse struct {
	FunctionResponses []liveFunctionResponse `json:"functionResponses"`
}

type liveFunctionResponse struct {
	ID       string         `json:"id,omitempty"`
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
}

func (session *liveSession) writeJSON(conn *websocket.Conn, value any) error {
	payload, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("marshal Gemini Live message: %w", err)
	}
	session.writeMutex.Lock()
	defer session.writeMutex.Unlock()
	return session.writePayloadLocked(conn, payload)
}

func (session *liveSession) writePayloadLocked(conn *websocket.Conn, payload []byte) error {
	if err := conn.SetWriteDeadline(time.Now().Add(liveWriteTimeout)); err != nil {
		return fmt.Errorf("set Gemini Live write deadline: %w", err)
	}
	if err := conn.WriteMessage(websocket.TextMessage, payload); err != nil {
		return fmt.Errorf("write Gemini Live message: %w", err)
	}
	return nil
}

// beginSendPendingToolCall rechecks cancellation after the write lock is acquired, so a
// cancellation that arrived while the response waited for the lock cannot be missed. A
// timeout is not a cancellation: its failure response is still sent to Gemini.
func (session *liveSession) beginSendPendingToolCall(id string, pending *pendingLiveToolCall) bool {
	session.toolCallsMutex.Lock()
	defer session.toolCallsMutex.Unlock()
	if id != "" && session.toolCalls[id] != pending {
		return false
	}
	pending.mutex.Lock()
	defer pending.mutex.Unlock()
	return !pending.cancelled && session.ctx.Err() == nil
}

func (session *liveSession) writePendingToolResponse(conn *websocket.Conn, call liveFunctionCall, pending *pendingLiveToolCall, result string) error {
	message := liveToolResponseMessage{
		ToolResponse: liveToolResponse{FunctionResponses: []liveFunctionResponse{{
			ID:       call.ID,
			Name:     call.Name,
			Response: map[string]any{"result": result},
		}}},
	}
	payload, err := json.Marshal(message)
	if err != nil {
		return fmt.Errorf("marshal Gemini Live message: %w", err)
	}
	session.writeMutex.Lock()
	defer session.writeMutex.Unlock()
	if !session.beginSendPendingToolCall(call.ID, pending) {
		session.removePendingToolCall(call.ID, pending)
		return nil
	}
	defer session.removePendingToolCall(call.ID, pending)
	return session.writePayloadLocked(conn, payload)
}

func (session *liveSession) writeAudio(conn *websocket.Conn, pcm []byte) error {
	message := liveRealtimeAudioMessage{
		RealtimeInput: liveRealtimeInput{
			Audio: liveAudioBlob{
				Data:     base64.StdEncoding.EncodeToString(pcm),
				MimeType: liveAudioInputMimeType,
			},
		},
	}
	return session.writeJSON(conn, message)
}

func (session *liveSession) readLoop(conn *websocket.Conn) {
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			if session.isEnding() || session.ctx.Err() != nil {
				return
			}
			session.finish(liveEndReasonError, fmt.Errorf("read Gemini Live message: %w", err))
			return
		}
		var message liveServerMessage
		if err := json.Unmarshal(data, &message); err != nil {
			if session.isEnding() || session.ctx.Err() != nil {
				return
			}
			session.finish(liveEndReasonError, fmt.Errorf("parse Gemini Live message: %w", err))
			return
		}
		if err := session.handleServerMessage(conn, &message); err != nil {
			if session.isEnding() || session.ctx.Err() != nil {
				return
			}
			session.finish(liveEndReasonError, err)
			return
		}
	}
}

func (session *liveSession) handleServerMessage(conn *websocket.Conn, message *liveServerMessage) error {
	if message.Error != nil {
		return fmt.Errorf("Gemini Live error: %s", message.Error.Message)
	}
	if message.GoAway != nil {
		log.Printf("Gemini Live session for device %q received goAway (time_left=%s)",
			session.config.deviceName, message.GoAway.TimeLeft)
	}
	if message.VoiceActivity != nil {
		switch strings.ToUpper(message.VoiceActivity.Type) {
		case "ACTIVITY_START":
			session.setUserSpeaking(true)
		case "ACTIVITY_END":
			session.setUserSpeaking(false)
		default:
			session.touchActivity()
		}
	}
	if message.ToolCallCancellation != nil {
		session.touchActivity()
		session.cancelToolCalls(message.ToolCallCancellation.IDs)
		log.Printf("Gemini Live session for device %q: tool calls cancelled: %v",
			session.config.deviceName, message.ToolCallCancellation.IDs)
	}
	if message.ServerContent != nil {
		session.handleServerContent(message.ServerContent)
	}
	if message.ToolCall != nil {
		if err := session.handleToolCall(conn, message.ToolCall); err != nil {
			return err
		}
	}
	return nil
}

func (session *liveSession) handleServerContent(content *liveServerContent) {
	activity := false
	if content.Interrupted {
		session.clearPlayback()
		session.signalInterruption()
		activity = true
	}
	if content.ModelTurn != nil {
		activity = true
		for _, part := range content.ModelTurn.Parts {
			if part.InlineData == nil {
				continue
			}
			mimeType := strings.ToLower(part.InlineData.MimeType)
			if mimeType != "" && !strings.HasPrefix(mimeType, "audio/pcm") {
				continue
			}
			audio, err := base64.StdEncoding.DecodeString(part.InlineData.Data)
			if err != nil {
				log.Printf("Gemini Live session for device %q: decode audio part: %v",
					session.config.deviceName, err)
				continue
			}
			if len(audio) == 0 {
				continue
			}
			session.enqueuePlayback(audio)
		}
	}
	if content.TurnComplete {
		session.resetPlaybackTurn()
	}
	if content.InputTranscription != nil || content.InterimInputTranscription != nil {
		activity = true
	}
	if content.OutputTranscription != nil {
		activity = true
	}
	if activity {
		session.touchActivity()
	}
}

// liveToolSpec describes one tool the Live session can declare and dispatch. A
// positive timeout runs the tool asynchronously and lets toolCallCancellation stop it;
// a zero timeout keeps it synchronous in the Gemini reader loop. kind names the tool in
// logs and timeout results.
type liveToolSpec struct {
	name        string
	kind        string
	description string
	parameters  *chatToolParameters
	timeout     time.Duration
	execute     func(ctx context.Context, call liveFunctionCall) (string, bool)
}

func (spec liveToolSpec) declaration() liveFunctionDeclaration {
	return liveFunctionDeclaration{
		Name:                 spec.name,
		Description:          spec.description,
		ParametersJSONSchema: spec.parameters,
	}
}

// liveToolSpecs returns the tools this session declares and can dispatch. Each new tool
// kind only needs a spec here (or a helper called from here). Shortcut editing and the
// text reply tool are deliberately absent because Gemini Live speaks directly and has
// no transcript-first shortcuts.
func (session *liveSession) liveToolSpecs() []liveToolSpec {
	specs := []liveToolSpec{{
		name:        "end_conversation",
		kind:        "conversation",
		description: "End the current conversation. Call this when the user asks to stop, says goodbye, or wants to finish talking.",
		execute: func(_ context.Context, _ liveFunctionCall) (string, bool) {
			log.Printf("Gemini Live session for device %q: ending conversation by model request",
				session.config.deviceName)
			return "ending conversation", true
		},
	}}
	if session.config.backend.Tools {
		for _, definition := range homeToolDefinitions() {
			parameters := definition.Function.Parameters
			specs = append(specs, liveToolSpec{
				name:        definition.Function.Name,
				kind:        "home command",
				description: definition.Function.Description,
				parameters:  &parameters,
				timeout:     liveHomeToolTimeout,
				execute:     executeLiveHomeToolCall,
			})
		}
		specs = append(specs, symphonyLiveToolSpecs()...)
		specs = append(specs, claudeLiveToolSpecs()...)
	}
	return specs
}

func (session *liveSession) liveToolFor(name string) (liveToolSpec, bool) {
	for _, spec := range session.liveToolSpecs() {
		if spec.name == name {
			return spec, true
		}
	}
	return liveToolSpec{}, false
}

func executeLiveHomeToolCall(ctx context.Context, call liveFunctionCall) (string, bool) {
	arguments := strings.TrimSpace(string(call.Args))
	if arguments == "" {
		arguments = "{}"
	}
	result := executeHomeToolCall(ctx, chatToolCall{
		Type:     "function",
		Function: chatToolCallFunction{Name: call.Name, Arguments: arguments},
	})
	return result, false
}

func (session *liveSession) handleToolCall(conn *websocket.Conn, toolCall *liveToolCall) error {
	if len(toolCall.FunctionCalls) == 0 {
		return nil
	}
	session.touchActivity()
	var responses []liveFunctionResponse
	endConversation := false
	for _, call := range toolCall.FunctionCalls {
		tool, ok := session.liveToolFor(call.Name)
		if !ok {
			result := session.rejectLiveTool(call.Name)
			responses = append(responses, liveFunctionResponse{
				ID:       call.ID,
				Name:     call.Name,
				Response: map[string]any{"result": result},
			})
			continue
		}
		if tool.timeout > 0 {
			session.startAsyncToolCall(conn, call, tool)
			continue
		}
		result, end := tool.execute(session.ctx, call)
		if end {
			endConversation = true
		}
		responses = append(responses, liveFunctionResponse{
			ID:       call.ID,
			Name:     call.Name,
			Response: map[string]any{"result": result},
		})
	}
	if len(responses) > 0 {
		message := liveToolResponseMessage{
			ToolResponse: liveToolResponse{FunctionResponses: responses},
		}
		if err := session.writeJSON(conn, message); err != nil {
			return err
		}
	}
	if endConversation {
		session.finish(liveEndReasonEndConversation, nil)
	}
	return nil
}

func (session *liveSession) rejectLiveTool(name string) string {
	if !session.config.backend.Tools {
		log.Printf("Gemini Live session for device %q rejected tool %q: tools are disabled",
			session.config.deviceName, name)
	} else {
		log.Printf("Gemini Live session for device %q rejected unsupported tool %q",
			session.config.deviceName, name)
	}
	return fmt.Sprintf("failed: unknown tool %q", name)
}

func (session *liveSession) startAsyncToolCall(conn *websocket.Conn, call liveFunctionCall, tool liveToolSpec) {
	ctx, cancel := context.WithTimeout(session.ctx, tool.timeout)
	pending := &pendingLiveToolCall{ctx: ctx, cancel: cancel}
	if call.ID != "" {
		session.toolCallsMutex.Lock()
		if session.toolCalls == nil {
			session.toolCalls = make(map[string]*pendingLiveToolCall)
		}
		session.toolCalls[call.ID] = pending
		session.toolCallsMutex.Unlock()
	}
	go func() {
		defer cancel()
		defer session.touchActivity()
		if !session.beginPendingToolCall(call.ID, pending) {
			session.removePendingToolCall(call.ID, pending)
			return
		}
		result, _ := tool.execute(ctx, call)
		if !pending.isCancelled() && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			log.Printf("Gemini Live %s %q timed out after %v", tool.kind, call.Name, tool.timeout)
			result = fmt.Sprintf("failed: %s timed out", tool.kind)
		}
		if err := session.writePendingToolResponse(conn, call, pending, result); err != nil && !session.isEnding() {
			session.finish(liveEndReasonError, err)
		}
	}()
}
