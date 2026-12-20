package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"regexp/syntax"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"havpe-server/api"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/mdns"
	"github.com/streamer45/silero-vad-go/speech"
	"google.golang.org/protobuf/proto"
)

// Message type IDs from the ESPHome native API proto (id) option.
// These are not generated as constants by protoc-gen-go and must be defined manually.
const (
	messageTypeHelloRequest                    uint32 = 1
	messageTypeHelloResponse                   uint32 = 2
	messageTypeAuthenticationRequest           uint32 = 3
	messageTypeAuthenticationResponse          uint32 = 4
	messageTypeDisconnectRequest               uint32 = 5
	messageTypeDisconnectResponse              uint32 = 6
	messageTypePingRequest                     uint32 = 7
	messageTypePingResponse                    uint32 = 8
	messageTypeDeviceInfoRequest               uint32 = 9
	messageTypeDeviceInfoResponse              uint32 = 10
	messageTypeListEntitiesRequest             uint32 = 11
	messageTypeListEntitiesDoneResponse        uint32 = 19
	messageTypeListEntitiesMediaPlayerResponse uint32 = 63
	messageTypeMediaPlayerStateResponse        uint32 = 64
	messageTypeMediaPlayerCommandRequest       uint32 = 65
	messageTypeSubscribeStatesRequest          uint32 = 20
	messageTypeSubscribeVoiceAssistantRequest  uint32 = 89
	messageTypeVoiceAssistantRequest           uint32 = 90
	messageTypeVoiceAssistantResponse          uint32 = 91
	messageTypeVoiceAssistantEventResponse     uint32 = 92
	messageTypeVoiceAssistantAudio             uint32 = 106
)

// pingInterval is how often the server proactively sends PingRequest to the device.
// This keeps the TCP connection alive and lets us detect a silently-dead device faster
// than the readDeadline alone would, because a missed ping response causes the next
// read to time out within readDeadline rather than waiting up to readDeadline from the
// last real message.
const pingInterval = 20 * time.Second

// preSpeechTimeout is how long to wait for speech before giving up. If the VAD has not
// detected any speech within this duration after the pipeline starts, we abort the run
// with "stt-no-text-recognized" rather than making the user wait for the full capture window.
const preSpeechTimeout = 3 * time.Second

// noAudioTimeout is how long a pipeline run may wait for its first audio chunk before the
// turn is ended. Without this check, a device that starts a turn but never streams audio
// leaves the pipeline active and the device listening forever. The check runs on incoming
// messages rather than on a timer, so it fires on the next message after the timeout: the
// device answers our 20 s ping, which puts the actual detection between roughly 8 and 28 s
// after the turn started. That imprecision is accepted in exchange for not adding a timer.
const noAudioTimeout = 8 * time.Second

// audioCaptureWindow is the hard maximum duration for audio collection. VAD-based
// end-of-speech detection will normally finalize the pipeline sooner, but this cap
// prevents infinite recording in noisy environments where silence never arrives. It was
// 15 s, which cut off long messages spoken without pauses. 30 s fits long commands while
// limiting how long a false trigger in a noisy room keeps the device listening.
const audioCaptureWindow = 30 * time.Second

// vadFrameSize is the number of bytes in one 32ms Silero VAD window at 16kHz 16-bit mono.
// 512 samples * 2 bytes/sample = 1024 bytes.
const vadFrameSize = 1024

// vadSampleRate is the audio sample rate expected by the VAD.
const vadSampleRate = 16000

// vadContextSampleCount is how many samples of the previous window Silero v5 requires in
// front of the window it is scoring. The model input is therefore 576 samples at 16kHz
// rather than the 512 samples of a bare window, and skipping the context makes speech
// score low and unstable.
const vadContextSampleCount = 64

// speechStartThreshold is the minimum Infer() probability required to begin speech.
// With the correct Silero v5 model, speech probabilities are 0.7-0.99 during speech.
const speechStartThreshold = 0.35

// speechContinueThreshold is the minimum Infer() probability to keep speech active once
// speech has started. Lower than start threshold to avoid mid-sentence cutoffs on brief
// pauses where probability dips. Must be high enough to not trigger on background noise
// (e.g. TV), which typically produces probabilities in the 0.15-0.3 range; that range was
// measured while Infer() was being called without the 64 samples of context Silero v5
// expects, so it is not a measurement of noise under the current model input. It was 0.5,
// above the start threshold, after the start threshold was lowered to 0.35; that made
// soft speech count as silence and cut quieter devices off mid-sentence.
const speechContinueThreshold = 0.3

// speechStartFramesRequired is the number of consecutive speech frames required before
// speech is considered started. This avoids starting on a single transient spike.
const speechStartFramesRequired = 3

// silenceFramesRequired is the number of consecutive non-speech 32ms frames that must
// follow detected speech before end-of-speech is declared. 1280ms / 32ms = 40 frames.
const silenceFramesRequired = 40

// sttTranscriptTimeout is how long runPipelineResponse waits for the finalized transcript
// from the Soniox WebSocket before giving up and treating it as an error.
const sttTranscriptTimeout = 10 * time.Second

// sttHandshakeTimeout bounds the Soniox WebSocket handshake so a stalled server cannot
// leave the worker dialing for the whole capture window.
const sttHandshakeTimeout = 5 * time.Second

// sttAudioQueueSize is the number of audio chunks the STT worker can buffer while it
// dials. A full audioCaptureWindow is 30s / 32ms approximately 938 chunks of 1024 bytes;
// 2048 leaves a large margin for bursts and alternate chunk sizes, and a chunk that
// overflows the queue is audio lost from the transcript, so headroom is cheap.
const sttAudioQueueSize = 2048

// settings holds runtime-configurable values that can be loaded from a JSON file and
// overridden by environment variables. The zero value is not valid; use the defaults
// defined in main().
type settings struct {
	SttLanguage string  `json:"stt_language"`
	TtsSpeed    float64 `json:"tts_speed"`
}

// currentSettings is the active settings, protected by settingsMutex.
var currentSettings settings
var settingsMutex sync.RWMutex

// settingsFilePath is the path to the settings JSON file, set from the -settings flag.
var settingsFilePath string

// sonioxHosts maps a Soniox region to its STT and TTS hostnames. The us cluster has no
// region prefix in its hostnames; every other cluster does.
func sonioxHosts(region string) (string, string, error) {
	switch region {
	case "us":
		return "stt-rt.soniox.com", "tts-rt.soniox.com", nil
	case "eu", "jp", "in":
		return "stt-rt." + region + ".soniox.com", "tts-rt." + region + ".soniox.com", nil
	default:
		return "", "", fmt.Errorf("SONIOX_REGION must be one of us, eu, jp, in (got %q)", region)
	}
}

// saveSettings writes the given settings to the file at path. The caller is responsible
// for ensuring the settings value is consistent (e.g. by holding settingsMutex before
// reading currentSettings and passing the copy here).
func saveSettings(path string, s settings) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal settings: %w", err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("write settings file: %w", err)
	}
	return nil
}

// readDeadline is the duration after which a read on the TCP connection times out.
// Set before every ReadFrame call. When the device silently disappears
// (power loss, no TCP RST), this prevents the server from blocking indefinitely until
// OS-level TCP keepalive fires (~2 hours on Linux).
const readDeadline = 60 * time.Second

// writeDeadline bounds writes to the device socket so a wedged connection cannot block
// a ping, tool response, or live-session teardown indefinitely.
const writeDeadline = 10 * time.Second

// backoffInitial is the starting delay for the reconnect backoff.
const backoffInitial = 1 * time.Second

// backoffMax is the maximum delay between reconnect attempts.
const backoffMax = 60 * time.Second

// sileroModelPath is where the Silero VAD model is loaded from at runtime. The model is
// not embedded in the binary, so the working directory must provide it.
const sileroModelPath = "silero_vad.onnx"

// ortMutex serialises every ONNX Runtime call in the process: Infer, and also creating
// and destroying detectors, which load and unload a model session. The detectors are
// independent of one another and ONNX Runtime sessions can run in parallel, so the
// reason is not the library's own state: the pinned silero-vad-go Infer() reads the
// output probability through a pointer after it has already released the tensor that
// owned that memory (infer_linux.go). Any ONNX Runtime call running on another
// goroutine in that window, Infer or otherwise, could hand that memory out again before
// the read, and the score would be garbage. With a single pipeline nothing else runs
// there; with several devices it would. Holding this lock around every call closes the
// window. It costs nothing noticeable, since scoring one 32 ms window takes well under a
// millisecond and the other calls happen once per connection. Only an upgraded library
// that fixes Infer() makes this unnecessary.
var ortMutex sync.Mutex

// newVADDetector loads the Silero VAD model into a fresh detector. The detector holds
// the RNN state of the audio it has scored so far, which means it can only ever be used
// by one pipeline at a time, so each device connection creates and destroys its own
// instead of sharing one.
func newVADDetector() (*speech.Detector, error) {
	ortMutex.Lock()
	defer ortMutex.Unlock()

	detector, err := speech.NewDetector(speech.DetectorConfig{
		ModelPath:            sileroModelPath,
		SampleRate:           16000,
		Threshold:            0.5,
		MinSilenceDurationMs: 800,
		SpeechPadMs:          30,
	})
	if err != nil {
		return nil, fmt.Errorf("create Silero VAD detector: %w", err)
	}
	return detector, nil
}

// destroyVADDetector releases a detector's ONNX Runtime session and environment. The
// detector must not be used afterwards.
func destroyVADDetector(detector *speech.Detector) error {
	ortMutex.Lock()
	defer ortMutex.Unlock()

	return detector.Destroy()
}

// connectionState holds what belongs to the device connection rather than to a single
// pipeline run: the VAD detector, the device name and the TTS reply the device was last
// pointed at. handleConnection creates it and hands it to the pipeline handlers next to
// the per-run pipelineState. Nothing in it lives in pipelineState because that value is
// replaced wholesale at the start and end of every run, and a field that has to be
// copied across each of those replacements by hand is one forgotten copy away from
// being lost.
type connectionState struct {
	// detector is this connection's Silero VAD instance. Its RNN state is what gets
	// reset at the start of each run; the instance itself is owned by handleConnection.
	detector *speech.Detector
	// deviceName is the ESPHome name of the device this connection serves. It tells
	// the device's pending TTS reply apart from other devices' and identifies the device
	// to the chat backend.
	deviceName string
	// publishedTTSStream is the reply stream this connection most recently published
	// for its device with setPendingTTSStream. It is kept so the stream can be closed
	// when the connection ends if the device never fetched it, which discardPendingTTSStream
	// decides by comparing it with what is still pending for the device.
	publishedTTSStream io.ReadCloser
	// mediaPlayerKey is the key of the device's media player entity, which is how the
	// volume commands and the volume state messages refer to it. Zero until the entity
	// list has named one; a real key is a hash, so zero would take a collision to
	// produce, and it stands for "the device has no media player" (or none seen yet).
	mediaPlayerKey uint32
	// mediaPlayerVolume is the media player's volume as last reported by the device, or
	// as last set by a command, in the range 0.0 to 1.0. It is only meaningful while
	// mediaPlayerVolumeKnown is true, which it is not until the device has reported the
	// volume once.
	mediaPlayerVolume      float32
	mediaPlayerVolumeKnown bool
	// backend is the chat backend this device uses, resolved from activeBackends when the
	// connection is created. It is nil in recording mode and in tests without backends.
	backend *chatBackend
	// history is the conversation sent ahead of the next transcript, kept until it ages
	// out or the connection ends.
	history []chatMessage
	// historyUpdatedAt is when the last successful turn was appended to history, used
	// to expire old conversations.
	historyUpdatedAt time.Time
	// baseURL is the device-facing HTTP base URL used for tone, error and live playback
	// streams.
	baseURL string
	// voiceAssistantFeatureFlags are the flags the device reported in DeviceInfoResponse.
	// A Gemini Live backend requires the live-session flag (256).
	voiceAssistantFeatureFlags uint32
	// liveMutex guards activeLive and connectionClosing. Live runs end from their own
	// goroutines when Gemini or playback ends, and a replacement start or connection
	// teardown must detach the old run before it can send stale events.
	liveMutex         sync.Mutex
	activeLive        *liveRun
	connectionClosing bool
}

// supportsLiveSession reports whether the device firmware advertised the live-session
// feature flag.
func (connection *connectionState) supportsLiveSession() bool {
	return connection.voiceAssistantFeatureFlags&uint32(api.VoiceAssistantFeature_VOICE_ASSISTANT_FEATURE_LIVE_SESSION) != 0
}

// clearHistory drops the conversation history and its timestamp.
func (connection *connectionState) clearHistory() {
	connection.history = nil
	connection.historyUpdatedAt = time.Time{}
}

// appendHistory adds a completed turn to the conversation history and records when it
// was appended.
func (connection *connectionState) appendHistory(messages []chatMessage) {
	connection.history = append(connection.history, messages...)
	connection.historyUpdatedAt = time.Now()
}

// handleMediaPlayerState stores the volume the device reported for its media player. State messages for any other entity are ignored. The connection's
// pipeline handlers run on the same goroutine as the read loop that calls this, so the
// fields need no lock.
func (connection *connectionState) handleMediaPlayerState(data []byte) {
	var state api.MediaPlayerStateResponse
	if err := proto.Unmarshal(data, &state); err != nil {
		log.Printf("unmarshal MediaPlayerStateResponse: %v", err)
		return
	}
	if state.GetKey() != connection.mediaPlayerKey {
		return
	}
	connection.mediaPlayerVolume = state.GetVolume()
	connection.mediaPlayerVolumeKnown = true
}

// sonioxAPIKey, sonioxVoice, sonioxSTTEndpoint and sonioxTTSEndpoint are the Soniox
// credentials, voice and region-specific endpoints resolved from the environment at
// startup. They are empty in tests that never call main().
var (
	sonioxAPIKey      string
	sonioxVoice       string
	sonioxSTTEndpoint string
	sonioxTTSEndpoint string
)

// pendingTTSStreams holds, per device name, the response body of the most recently
// started TTS request for that device, waiting for it to fetch the stream from
// /tts/<device-name>.mp3. It is protected by ttsStreamsMutex.
var pendingTTSStreams = map[string]io.ReadCloser{}
var ttsStreamsMutex sync.Mutex

// setPendingTTSStream makes stream the one TTS stream the named device may fetch. A
// stream that was never fetched is closed here because the device plays every reply
// through its single URL, so an unread body would otherwise leak its connection until
// it timed out.
func setPendingTTSStream(deviceName string, stream io.ReadCloser) {
	ttsStreamsMutex.Lock()
	previous := pendingTTSStreams[deviceName]
	pendingTTSStreams[deviceName] = stream
	ttsStreamsMutex.Unlock()
	if previous != nil {
		previous.Close()
	}
}

// takePendingTTSStream returns the named device's pending TTS stream and clears it, so
// a second fetch of the device's URL cannot replay audio it already started playing. It
// returns nil when the device has no pending stream.
func takePendingTTSStream(deviceName string) io.ReadCloser {
	ttsStreamsMutex.Lock()
	defer ttsStreamsMutex.Unlock()
	stream := pendingTTSStreams[deviceName]
	delete(pendingTTSStreams, deviceName)
	return stream
}

// discardPendingTTSStream closes the named device's stream unless the audio handler has
// already taken it. The handler takes the stream before reading it, so an owned stream
// must not be closed here while it is being relayed to the device.
func discardPendingTTSStream(deviceName string, stream io.ReadCloser) {
	if stream == nil {
		return
	}
	ttsStreamsMutex.Lock()
	if pendingTTSStreams[deviceName] != stream {
		ttsStreamsMutex.Unlock()
		return
	}
	delete(pendingTTSStreams, deviceName)
	ttsStreamsMutex.Unlock()
	stream.Close()
}

// shortcutClient is used for shortcut webhooks. Shortcuts hit local services that answer
// quickly, so 10 seconds only catches a service that is down or hung. Redirect
// destinations run through the home command guard and the default ten-redirect limit is
// retained.
var shortcutClient = &http.Client{
	Timeout: 10 * time.Second,
	CheckRedirect: func(request *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("stopped after 10 redirects")
		}
		if err := validateShortcutRequestURL(request.URL.String()); err != nil {
			return fmt.Errorf("redirect destination is not allowed")
		}
		return nil
	},
}

// ttsClient limits only the wait for the TTS response headers. A total timeout
// (http.Client.Timeout) would also cover reading the body, which would cut off long
// replies once the audio is streamed to the device. The default transport is cloned so
// that its dial and TLS handshake timeouts still apply.
var ttsClient = func() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 10 * time.Second
	return &http.Client{Transport: transport}
}()

// chatClient is used for chat completion requests. Each request carries the overall
// reply deadline context set in requestReply, which keeps a stalled backend or tool loop
// under the device's 60 second pipeline timeout.
var chatClient = &http.Client{}

// chatToolCallFunction is the function name and JSON-encoded arguments of a tool call.
type chatToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// chatToolCall is one function tool call returned by the assistant.
type chatToolCall struct {
	ID       string               `json:"id"`
	Type     string               `json:"type"`
	Function chatToolCallFunction `json:"function"`
	// ExtraContent holds provider-specific fields such as Gemini's thought_signature.
	// It must be echoed back verbatim on assistant messages, because Gemini 3/4 reject
	// a follow-up request that drops it.
	ExtraContent json.RawMessage `json:"extra_content,omitempty"`
}

// chatMessage is one message in the conversation history or a chat completion request.
type chatMessage struct {
	Role       string         `json:"role"`
	Content    string         `json:"content,omitempty"`
	ToolCalls  []chatToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	// ExtraContent holds provider-specific fields such as Gemini's thought_signature.
	// It must be echoed back verbatim on assistant messages, because Gemini 3/4 reject
	// a follow-up request that drops it.
	ExtraContent json.RawMessage `json:"extra_content,omitempty"`
}

// backendConfig is one backend entry as written in the -backends file.
type backendConfig struct {
	BaseURL          string `json:"base_url"`
	APIKey           string `json:"api_key"`
	APIKeyEnv        string `json:"api_key_env"`
	Model            string `json:"model"`
	SystemPrompt     string `json:"system_prompt"`
	SystemPromptFile string `json:"system_prompt_file"`
	Tools            bool   `json:"tools"`
	Live             bool   `json:"live"`
	Voice            string `json:"voice"`
}

// backendsFile is the JSON shape of the -backends file.
type backendsFile struct {
	Default  string                   `json:"default"`
	Devices  map[string]string        `json:"devices"`
	Backends map[string]backendConfig `json:"backends"`
}

// chatBackend is a backend with its environment-variable key resolved at startup.
type chatBackend struct {
	Name         string
	BaseURL      string
	APIKey       string
	APIKeyEnv    string // Environment variable the key came from, or empty when written in the backends file.
	Model        string
	SystemPrompt string
	Tools        bool
	Live         bool
	Voice        string
}

// backendsConfig maps devices to their resolved backends. A device without an entry uses
// Default.
type backendsConfig struct {
	Default  *chatBackend
	Devices  map[string]*chatBackend
	Backends map[string]*chatBackend
}

// backendForDevice returns the backend configured for deviceName, falling back to the
// default. It returns nil when no backends were loaded, which happens in recording mode
// and in tests that never call main().
func (config *backendsConfig) backendForDevice(deviceName string) *chatBackend {
	if config == nil {
		return nil
	}
	if backend, ok := config.Devices[deviceName]; ok {
		return backend
	}
	return config.Default
}

// usesSoniox reports whether any device resolves to a non-Live backend. A Live-only
// setup does not need SONIOX_API_KEY at startup; a mixed setup still does for its
// non-Live devices.
func (config *backendsConfig) usesSoniox() bool {
	if config == nil {
		return false
	}
	if config.Default != nil && !config.Default.Live {
		return true
	}
	for _, backend := range config.Devices {
		if !backend.Live {
			return true
		}
	}
	return false
}

// usesTools reports whether any configured backend has home tools enabled.
func (config *backendsConfig) usesTools() bool {
	if config == nil {
		return false
	}
	for _, backend := range config.Backends {
		if backend.Tools {
			return true
		}
	}
	if config.Default != nil && config.Default.Tools {
		return true
	}
	for _, backend := range config.Devices {
		if backend.Tools {
			return true
		}
	}
	return false
}

// loadBackends reads and validates the -backends file and resolves each backend's API key,
// either written in the file as api_key or read from the environment variable named by
// api_key_env. Exactly one of the two must be set, so it is never ambiguous which key a
// backend uses. Any error stops startup because a misconfigured backend would otherwise
// only fail when the first utterance reaches it.
func loadBackends(path string) (*backendsConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read backends file: %w", err)
	}
	var file backendsFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("parse backends file: %w", err)
	}
	if file.Default == "" {
		return nil, fmt.Errorf("backends file must name a default backend")
	}
	if len(file.Backends) == 0 {
		return nil, fmt.Errorf("backends file must define at least one backend")
	}

	resolved := make(map[string]*chatBackend, len(file.Backends))
	for name, backend := range file.Backends {
		if backend.Live {
			if backend.BaseURL != "" {
				parsed, err := url.Parse(backend.BaseURL)
				if err != nil || (parsed.Scheme != "ws" && parsed.Scheme != "wss") || parsed.Host == "" {
					return nil, fmt.Errorf("backend %q: live base_url must be a ws:// or wss:// URL", name)
				}
			}
		} else if backend.BaseURL == "" {
			return nil, fmt.Errorf("backend %q: base_url is required", name)
		}
		if backend.Voice != "" && !backend.Live {
			return nil, fmt.Errorf("backend %q: voice is only supported on live backends", name)
		}
		if (backend.APIKey == "") == (backend.APIKeyEnv == "") {
			return nil, fmt.Errorf("backend %q: set exactly one of api_key and api_key_env", name)
		}
		if backend.Model == "" {
			return nil, fmt.Errorf("backend %q: model is required", name)
		}
		apiKey := backend.APIKey
		if backend.APIKeyEnv != "" {
			apiKey = os.Getenv(backend.APIKeyEnv)
			if apiKey == "" {
				return nil, fmt.Errorf("backend %q: environment variable %s is empty", name, backend.APIKeyEnv)
			}
		}
		if strings.TrimSpace(apiKey) == "" {
			return nil, fmt.Errorf("backend %q: api key is empty", name)
		}
		if backend.SystemPrompt != "" && backend.SystemPromptFile != "" {
			return nil, fmt.Errorf("backend %q: set at most one of system_prompt and system_prompt_file", name)
		}
		systemPrompt := backend.SystemPrompt
		if backend.SystemPromptFile != "" {
			promptPath := backend.SystemPromptFile
			if !filepath.IsAbs(promptPath) {
				promptPath = filepath.Join(filepath.Dir(path), promptPath)
			}
			promptData, err := os.ReadFile(promptPath)
			if err != nil {
				return nil, fmt.Errorf("backend %q: read system_prompt_file: %w", name, err)
			}
			systemPrompt = string(promptData)
		}
		baseURL := backend.BaseURL
		if baseURL == "" && backend.Live {
			baseURL = geminiLiveEndpoint
		}
		resolved[name] = &chatBackend{
			Name:         name,
			BaseURL:      strings.TrimRight(baseURL, "/"),
			APIKey:       apiKey,
			APIKeyEnv:    backend.APIKeyEnv,
			Model:        backend.Model,
			SystemPrompt: systemPrompt,
			Tools:        backend.Tools,
			Live:         backend.Live,
			Voice:        backend.Voice,
		}
	}

	defaultBackend, ok := resolved[file.Default]
	if !ok {
		return nil, fmt.Errorf("default backend %q is not defined in backends", file.Default)
	}

	devices := make(map[string]*chatBackend, len(file.Devices))
	for deviceName, backendName := range file.Devices {
		backend, ok := resolved[backendName]
		if !ok {
			return nil, fmt.Errorf("device %q references unknown backend %q", deviceName, backendName)
		}
		devices[deviceName] = backend
	}

	return &backendsConfig{Default: defaultBackend, Devices: devices, Backends: resolved}, nil
}

// activeBackends holds the loaded backends. It is nil in recording mode and in tests that
// never call main().
var activeBackends *backendsConfig

// homeCommandURL is the secret URL home tool commands are POSTed to. It is read at
// startup even when no backend has tools enabled so stored home shortcuts stay
// protected, and must never be logged.
var homeCommandURL string

// homeCommandClient sends home tool commands to Gweet. It only waits for Gweet to accept
// the request; Gweet is one-way and does not report when the command has run. Redirects
// are not followed because Gweet is one-way and a 3xx is a failed command.
var homeCommandClient = &http.Client{
	CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// shortcut pairs a compiled regular expression with the URL to POST to when the
// expression matches a transcript. rawPattern holds the original pattern string
// (without the (?i) prefix) so it can be written back to disk without accumulating
// repeated (?i) prefixes across load/save cycles.
type shortcut struct {
	Pattern    *regexp.Regexp
	rawPattern string
	URL        string
}

// shortcuts is the list of active shortcuts, protected by shortcutsMutex.
// A future CRUD API will write to this slice, hence the RWMutex.
var shortcuts []shortcut
var shortcutsMutex sync.RWMutex

// shortcutsFilePath is the path to the shortcuts JSON file, set from the -shortcuts
// flag. It is stored here so the API handlers can pass it to loadShortcuts and
// saveShortcuts without threading it through every call.
var shortcutsFilePath string

// backendsFilePath is the path to the chat backends JSON file, set from the -backends
// flag.
var backendsFilePath string

// recordDir is the directory path set from the -record-dir flag. When non-empty,
// the server operates in recording mode: utterances are saved as WAV files to this
// directory and the Soniox and backends configuration are not required.
var recordDir string

// recordingFileCounter is the global sequential file number for recorded utterances.
// It persists across pipeline triggers so that files are numbered continuously across
// multiple wake-word activations (001.wav, 002.wav, ...). Recording mode has no STT
// worker, so it is only ever touched from the connection's read loop, but the mutex
// keeps the next-number choice and its increment atomic should recordings ever end on
// more than one goroutine (one per device).
var recordingFileCounter int
var recordingFileCounterMutex sync.Mutex

// apiPassword is the password required for HTTP Basic Auth on the shortcuts CRUD
// endpoints. Read from API_PASSWORD at startup; required when -shortcuts is set.
var apiPassword string

// compileShortcutPattern strips all leading (?i) prefixes from raw (to clean up
// accumulated prefixes from existing files, e.g. "(?i)(?i)(?i)pattern"), then
// compiles the pattern with a single (?i) prepended so all shortcuts are always
// case-insensitive. It returns the compiled regexp, the cleaned raw pattern
// (without any (?i) prefix), and any error.
func compileShortcutPattern(raw string) (*regexp.Regexp, string, error) {
	cleaned := raw
	for strings.HasPrefix(cleaned, "(?i)") {
		cleaned = strings.TrimPrefix(cleaned, "(?i)")
	}
	compiled, err := regexp.Compile("(?i)" + cleaned)
	if err != nil {
		return nil, "", err
	}
	return compiled, cleaned, nil
}

// loadShortcuts reads the JSON file at path and returns a slice of compiled shortcuts.
// The file format is an array of [regex, url] pairs: [["pattern", "https://..."], ...].
// Returns an error if the file cannot be read, the JSON is malformed, or any regex fails
// to compile. The caller must hold shortcutsMutex (or be the only goroutine accessing
// shortcuts) before calling this function.
func loadShortcuts(path string) ([]shortcut, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read shortcuts file: %w", err)
	}

	var raw [][2]string
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse shortcuts JSON: %w", err)
	}

	result := make([]shortcut, 0, len(raw))
	for index, pair := range raw {
		compiled, cleaned, err := compileShortcutPattern(pair[0])
		if err != nil {
			return nil, fmt.Errorf("shortcuts[%d]: compile regex %q: %w", index, pair[0], err)
		}
		result = append(result, shortcut{Pattern: compiled, rawPattern: cleaned, URL: pair[1]})
	}
	return result, nil
}

// saveShortcuts writes the given shortcuts slice to the file at path.
// The output format matches what loadShortcuts expects: [["pattern", "url"], ...].
// The caller must hold shortcutsMutex before calling this function.
func saveShortcuts(path string, list []shortcut) error {
	raw := make([][2]string, len(list))
	for index, s := range list {
		raw[index] = [2]string{s.rawPattern, s.URL}
	}

	data, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal shortcuts: %w", err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("write shortcuts file: %w", err)
	}
	return nil
}

// requireAuth checks HTTP Basic Auth against apiPassword. The username is ignored;
// only the password must match. Returns true if auth is valid. On failure it writes
// a 401 response with a WWW-Authenticate header and returns false.
func requireAuth(w http.ResponseWriter, r *http.Request) bool {
	_, password, ok := r.BasicAuth()
	if !ok || password != apiPassword {
		w.Header().Set("WWW-Authenticate", `Basic realm="havpe"`)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return false
	}
	return true
}

// shortcutsAsJSON serialises the given shortcuts slice as a [][2]string JSON array.
func shortcutsAsJSON(list []shortcut) ([]byte, error) {
	raw := make([][2]string, len(list))
	for index, s := range list {
		raw[index] = [2]string{s.rawPattern, s.URL}
	}

	data, err := json.Marshal(raw)
	if err != nil {
		return nil, fmt.Errorf("marshal shortcuts: %w", err)
	}
	return data, nil
}

// handleGetShortcuts handles GET /shortcuts. Reads the file from disk, updates the
// in-memory slice, and returns the current list as JSON.
func handleGetShortcuts(w http.ResponseWriter, r *http.Request) {
	if !requireAuth(w, r) {
		return
	}

	shortcutsMutex.Lock()
	loaded, err := loadShortcuts(shortcutsFilePath)
	if err != nil {
		shortcutsMutex.Unlock()
		http.Error(w, "load shortcuts: "+err.Error(), http.StatusInternalServerError)
		return
	}
	shortcuts = loaded
	list := loaded
	shortcutsMutex.Unlock()

	data, err := shortcutsAsJSON(list)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

// handlePostShortcuts handles POST /shortcuts. Reads the file from disk, appends a new
// shortcut from the request body (a ["regex", "url"] pair), saves, updates the in-memory
// slice, and returns 201 with the full updated list.
func handlePostShortcuts(w http.ResponseWriter, r *http.Request) {
	if !requireAuth(w, r) {
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	var pair [2]string
	if err := json.Unmarshal(body, &pair); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	compiled, cleaned, err := compileShortcutPattern(pair[0])
	if err != nil {
		http.Error(w, "invalid regex: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := validateShortcutHomeQueries(compiled, pair[1]); err != nil {
		http.Error(w, "invalid command: "+err.Error(), http.StatusBadRequest)
		return
	}

	shortcutsMutex.Lock()
	loaded, err := loadShortcuts(shortcutsFilePath)
	if err != nil {
		shortcutsMutex.Unlock()
		http.Error(w, "load shortcuts: "+err.Error(), http.StatusInternalServerError)
		return
	}
	newIndex := len(loaded)
	loaded = append(loaded, shortcut{Pattern: compiled, rawPattern: cleaned, URL: pair[1]})
	if err := saveShortcuts(shortcutsFilePath, loaded); err != nil {
		shortcutsMutex.Unlock()
		http.Error(w, "save shortcuts: "+err.Error(), http.StatusInternalServerError)
		return
	}
	shortcuts = loaded
	list := loaded
	shortcutsMutex.Unlock()

	log.Printf("added shortcut at index %d with regex %q", newIndex, cleaned)

	data, err := shortcutsAsJSON(list)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	w.Write(data)
}

// handlePutShortcut handles PUT /shortcuts/{index}. Reads the file from disk, replaces
// the shortcut at the given index with the pair from the request body, saves, updates
// the in-memory slice, and returns 200 with the full updated list. Returns 400 on invalid
// regex, 404 on out-of-range index.
func handlePutShortcut(w http.ResponseWriter, r *http.Request, index int) {
	if !requireAuth(w, r) {
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read request body: "+err.Error(), http.StatusBadRequest)
		return
	}
	var pair [2]string
	if err := json.Unmarshal(body, &pair); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	compiled, cleaned, err := compileShortcutPattern(pair[0])
	if err != nil {
		http.Error(w, "invalid regex: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := validateShortcutHomeQueries(compiled, pair[1]); err != nil {
		http.Error(w, "invalid command: "+err.Error(), http.StatusBadRequest)
		return
	}

	shortcutsMutex.Lock()
	loaded, err := loadShortcuts(shortcutsFilePath)
	if err != nil {
		shortcutsMutex.Unlock()
		http.Error(w, "load shortcuts: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if index < 0 || index >= len(loaded) {
		shortcutsMutex.Unlock()
		http.Error(w, "index out of range", http.StatusNotFound)
		return
	}
	loaded[index] = shortcut{Pattern: compiled, rawPattern: cleaned, URL: pair[1]}
	if err := saveShortcuts(shortcutsFilePath, loaded); err != nil {
		shortcutsMutex.Unlock()
		http.Error(w, "save shortcuts: "+err.Error(), http.StatusInternalServerError)
		return
	}
	shortcuts = loaded
	list := loaded
	shortcutsMutex.Unlock()

	log.Printf("updated shortcut at index %d with regex %q", index, cleaned)

	data, err := shortcutsAsJSON(list)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

// handleDeleteShortcut handles DELETE /shortcuts/{index}. Reads the file from disk,
// removes the shortcut at the given index, saves, updates the in-memory slice, and
// returns 200 with the full updated list. Returns 404 on out-of-range index.
func handleDeleteShortcut(w http.ResponseWriter, r *http.Request, index int) {
	if !requireAuth(w, r) {
		return
	}

	shortcutsMutex.Lock()
	loaded, err := loadShortcuts(shortcutsFilePath)
	if err != nil {
		shortcutsMutex.Unlock()
		http.Error(w, "load shortcuts: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if index < 0 || index >= len(loaded) {
		shortcutsMutex.Unlock()
		http.Error(w, "index out of range", http.StatusNotFound)
		return
	}
	oldPattern := loaded[index].rawPattern
	loaded = append(loaded[:index], loaded[index+1:]...)
	if err := saveShortcuts(shortcutsFilePath, loaded); err != nil {
		shortcutsMutex.Unlock()
		http.Error(w, "save shortcuts: "+err.Error(), http.StatusInternalServerError)
		return
	}
	shortcuts = loaded
	list := loaded
	shortcutsMutex.Unlock()

	log.Printf("deleted shortcut at index %d with regex %q", index, oldPattern)

	data, err := shortcutsAsJSON(list)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(data)
}

// handleShortcutsWithIndex dispatches PUT and DELETE requests for /shortcuts/{index}.
// It parses the index from the URL path and routes to the appropriate handler.
func handleShortcutsWithIndex(w http.ResponseWriter, r *http.Request) {
	// Path is /shortcuts/{index}; strip the /shortcuts/ prefix to get the index string.
	indexStr := strings.TrimPrefix(r.URL.Path, "/shortcuts/")
	index, err := strconv.Atoi(indexStr)
	if err != nil {
		http.Error(w, "invalid index", http.StatusBadRequest)
		return
	}
	switch r.Method {
	case http.MethodPut:
		handlePutShortcut(w, r, index)
	case http.MethodDelete:
		handleDeleteShortcut(w, r, index)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleShortcuts dispatches GET and POST requests for /shortcuts (no index).
func handleShortcuts(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		handleGetShortcuts(w, r)
	case http.MethodPost:
		handlePostShortcuts(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// settingsUpdate is used to decode a PUT /settings request body. Pointer fields allow
// partial updates: a nil pointer means the field was omitted from the request and the
// current value should be kept unchanged.
type settingsUpdate struct {
	SttLanguage *string  `json:"stt_language"`
	TtsSpeed    *float64 `json:"tts_speed"`
}

// handleSettings handles GET and PUT requests for /settings. GET returns the current
// settings as JSON. PUT accepts a partial JSON body and updates only the fields that
// are present, then persists to disk.
func handleSettings(w http.ResponseWriter, r *http.Request) {
	if !requireAuth(w, r) {
		return
	}

	switch r.Method {
	case http.MethodGet:
		settingsMutex.RLock()
		data, err := json.Marshal(currentSettings)
		settingsMutex.RUnlock()
		if err != nil {
			http.Error(w, "marshal settings: "+err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(data)

	case http.MethodPut:
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read request body: "+err.Error(), http.StatusBadRequest)
			return
		}
		var update settingsUpdate
		if err := json.Unmarshal(body, &update); err != nil {
			http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
			return
		}

		settingsMutex.Lock()
		candidate := currentSettings
		if update.SttLanguage != nil {
			candidate.SttLanguage = *update.SttLanguage
		}
		if update.TtsSpeed != nil {
			candidate.TtsSpeed = *update.TtsSpeed
		}
		if candidate.SttLanguage == "" {
			settingsMutex.Unlock()
			http.Error(w, "stt_language must not be empty", http.StatusBadRequest)
			return
		}
		if candidate.TtsSpeed <= 0 {
			settingsMutex.Unlock()
			http.Error(w, "tts_speed must be positive", http.StatusBadRequest)
			return
		}
		currentSettings = candidate
		snapshot := currentSettings
		settingsMutex.Unlock()

		if err := saveSettings(settingsFilePath, snapshot); err != nil {
			http.Error(w, "save settings: "+err.Error(), http.StatusInternalServerError)
			return
		}
		log.Printf("settings updated: stt_language=%s tts_speed=%.2f", snapshot.SttLanguage, snapshot.TtsSpeed)

		data, err := json.Marshal(snapshot)
		if err != nil {
			http.Error(w, "marshal settings: "+err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(data)

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// expandCustomShortcutURL expands regexp capture placeholders in the query parameter
// values of shortcutURL. Only a field whose expanded value differs is rewritten; every
// other raw field is kept byte-for-byte, so field order, encoding, and bare flags are
// preserved and a URL with no placeholders is returned exactly as stored. Path, host,
// and parameter names are never touched, and a field that cannot be decoded is left as
// is while other fields are still expanded.
func expandCustomShortcutURL(pattern *regexp.Regexp, transcript string, match []int, shortcutURL string) string {
	beforeFragment, fragment, hasFragment := strings.Cut(shortcutURL, "#")
	base, rawQuery, hasQuery := strings.Cut(beforeFragment, "?")
	if !hasQuery {
		return shortcutURL
	}
	fields := strings.Split(rawQuery, "&")
	changed := false
	for index, field := range fields {
		key, rawValue, hasValue := strings.Cut(field, "=")
		if !hasValue {
			continue
		}
		value, err := url.QueryUnescape(rawValue)
		if err != nil {
			continue
		}
		expandedValue := string(pattern.ExpandString(nil, value, transcript, match))
		if expandedValue == value {
			continue
		}
		fields[index] = key + "=" + url.QueryEscape(expandedValue)
		changed = true
	}
	if !changed {
		return shortcutURL
	}
	query := strings.Join(fields, "&")
	if hasFragment {
		return base + "?" + query + "#" + fragment
	}
	return base + "?" + query
}

// tryShortcut checks the transcript against the loaded shortcuts under a read lock.
// The first matching shortcut wins and POSTs an empty body. Home shortcuts are
// recognised from the stored URL before expansion: only the command is expanded,
// validated with validateHomeCommand, and turned back into a request URL, so an
// unvalidated home command is never POSTed. Custom shortcut query values are expanded
// at match time. Returns (true, nil) on a 200 response, (true, err) on an invalid
// expanded home command, a non-200 response, or a network error, and (false, nil) when
// no shortcut matches. Shortcut URLs are secret, so only the regex and, for home
// shortcuts, the validated command are logged or returned.
func tryShortcut(transcript string) (bool, error) {
	shortcutsMutex.RLock()
	defer shortcutsMutex.RUnlock()

	for _, shortcut := range shortcuts {
		match := shortcut.Pattern.FindStringSubmatchIndex(transcript)
		if match == nil {
			continue
		}
		statusShortcutMatches.Add(1)
		if homeCommandURL == "" && shortcutHasCommandQuery(shortcut.URL) {
			log.Printf("shortcut %q cannot send a home command: HOME_COMMAND_URL is not configured", shortcut.Pattern)
			return true, fmt.Errorf("shortcut %q cannot send a home command: HOME_COMMAND_URL is not configured", shortcut.Pattern)
		}
		var requestURL string
		if commandTemplate, ok := homeShortcutCommand(shortcut.URL); ok {
			expandedCommand := string(shortcut.Pattern.ExpandString(nil, commandTemplate, transcript, match))
			if err := validateHomeCommand(expandedCommand); err != nil {
				log.Printf("shortcut %q expanded to an invalid home command", shortcut.Pattern)
				return true, fmt.Errorf("shortcut %q expanded to an invalid home command", shortcut.Pattern)
			}
			log.Printf("shortcut matched %q -> home command %q", shortcut.Pattern, expandedCommand)
			builtURL, err := buildHomeCommandURL(expandedCommand)
			if err != nil {
				return true, fmt.Errorf("shortcut %q: %w", shortcut.Pattern, err)
			}
			requestURL = builtURL
		} else {
			log.Printf("shortcut matched %q -> custom shortcut", shortcut.Pattern)
			requestURL = expandCustomShortcutURL(shortcut.Pattern, transcript, match, shortcut.URL)
			if err := validateShortcutRequestURL(requestURL); err != nil {
				log.Printf("shortcut %q expanded to an invalid home command", shortcut.Pattern)
				return true, fmt.Errorf("shortcut %q expanded to an invalid home command", shortcut.Pattern)
			}
		}
		response, err := shortcutClient.Post(requestURL, "", nil)
		if err != nil {
			log.Printf("shortcut %q POST failed: request failed (%T)", shortcut.Pattern, err)
			return true, fmt.Errorf("shortcut %q POST failed: request failed", shortcut.Pattern)
		}
		// Drain and close the body immediately; we return right after this block.
		_, _ = io.Copy(io.Discard, response.Body)
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			log.Printf("shortcut %q returned status %d", shortcut.Pattern, response.StatusCode)
			return true, fmt.Errorf("shortcut %q returned status %d", shortcut.Pattern, response.StatusCode)
		}
		return true, nil
	}
	return false, nil
}

// pipelineState holds all mutable state for a single voice pipeline run.
// It is replaced wholesale at the start of each new run and zeroed when the run ends,
// so it must hold nothing that outlives a run: that lives in connectionState.
type pipelineState struct {
	// detector is this connection's Silero VAD instance. It is not part of any single
	// run: its RNN state is what gets reset at the start of each run, and the instance
	// itself is owned by handleConnection. It is nil in tests that never score audio.
	detector *speech.Detector
	// active is true while we are collecting audio for the current run.
	// It is set to false after runPipelineResponse completes so that straggler
	// audio frames arriving before the device processes RUN_END are silently dropped.
	active bool
	// startTime is when the pipeline run began (i.e. when start=true was received).
	// Audio collection stops once audioCaptureWindow has elapsed since startTime.
	startTime time.Time
	// firstAudioTime is when the first audio chunk of the run arrived. preSpeechTimeout
	// is measured from here rather than from startTime because the device can play a
	// wake chime before opening its microphone, which would otherwise eat into the
	// window in which the user is expected to start speaking. Zero until the first
	// chunk is seen.
	firstAudioTime time.Time
	// peakSpeechProbability is the highest Silero probability seen in this run. It is
	// logged when the pre-speech timeout fires so the threshold can be tuned against
	// real audio instead of guessing.
	peakSpeechProbability float32
	// peakSilenceRunProbability is the highest Silero probability seen since the current
	// silence run began, i.e. across the frames counted by consecutiveSilenceFrames. It is
	// logged at end-of-speech so a run that ended on near-threshold audio can be told
	// apart from one that ended on pure silence.
	peakSilenceRunProbability float32
	// audioBuffer accumulates PCM chunks from the device.
	audioBuffer []byte
	// vadStartSent tracks whether STT_VAD_START has been sent for this run,
	// so we only send it on the first audio chunk.
	vadStartSent bool
	// vadFrameBuffer holds leftover bytes from the previous audio chunk that did not
	// fill a complete 1024-byte VAD window. Carried forward until the next chunk arrives.
	vadFrameBuffer []byte
	// vadContext holds the last 64 samples of the previous VAD window, which Silero v5
	// requires in front of the next window. The zero value gives the first window of a
	// run a context of silence, which is what the reference Silero implementation does.
	vadContext [vadContextSampleCount]float32
	// speechDetected is true once the VAD has classified at least one frame as speech.
	// End-of-speech is only declared after speech has been detected.
	speechDetected bool
	// consecutiveSpeechFrames counts how many consecutive frames crossed the start threshold
	// before speechDetected becomes true.
	consecutiveSpeechFrames int
	// consecutiveSilenceFrames counts how many consecutive non-speech frames have been
	// seen since the last speech frame. Reset to zero whenever a speech frame arrives.
	consecutiveSilenceFrames int
	// lastSpeechEndTime is when the last end-of-speech was detected in recording mode.
	// Zero value means no speech has ended yet in this session, in which case startTime
	// is used for the inter-utterance silence timeout.
	lastSpeechEndTime time.Time
	// sttWorker streams audio to the Soniox realtime STT API from a background
	// goroutine. Nil when the pipeline is not active or when running in recording mode.
	sttWorker *sttWorker
	// transcriptChannel receives the finalized transcript text from the Soniox
	// WebSocket reader goroutine. Buffered with capacity 1 so the goroutine never blocks.
	transcriptChannel chan string
	// live is the Gemini Live run for this pipeline. It is nil for recording and
	// non-Live runs.
	live *liveRun
}

// httpPort is the port on which the HTTP server serves TTS audio files.
// Defined as a const so it is easy to change without hunting through the code.
const httpPort = 8085

// discoverVoicePEs browses for _esphomelib._tcp mDNS services and returns the IPv4
// address of every entry whose hostname starts with "home-assistant-voice" (case-insensitive),
// keyed by hostname. It returns an empty map when nothing matches: no device being
// online right now is not a failure, the next browse may find one. It only returns an
// error when the mDNS query itself fails. Addresses rather than hostnames are returned
// because .local mDNS names don't resolve inside Docker containers.
func discoverVoicePEs() (map[string]string, error) {
	const (
		service        = "_esphomelib._tcp"
		browseTimeout  = 5 * time.Second
		hostnamePrefix = "home-assistant-voice"
	)

	// The entries channel must be buffered and read concurrently: the library sends
	// to it inside Query() without closing it, so we collect in a goroutine. It only
	// keeps the pointers it is given and reads nothing from them, because the client
	// may still be filling an entry in while it sends it. The entries are read once
	// Query has returned, after which the client no longer touches them.
	entries := make(chan *mdns.ServiceEntry, 16)
	params := mdns.DefaultParams(service)
	params.Entries = entries
	params.Timeout = browseTimeout

	log.Printf("browsing for %s mDNS services for %v", service, browseTimeout)

	var received []*mdns.ServiceEntry
	done := make(chan struct{})
	go func() {
		defer close(done)
		for entry := range entries {
			received = append(received, entry)
		}
	}()

	queryErr := mdns.Query(params)
	// The channel is closed and the collector waited for whether Query succeeded or
	// not: leaving it blocked on a channel nobody sends to would leak a goroutine for
	// every failed browse.
	close(entries)
	<-done
	if queryErr != nil {
		return nil, fmt.Errorf("mDNS query: %w", queryErr)
	}

	// Keyed by trimmed hostname to de-duplicate responses from the same device
	// arriving on multiple interfaces or as retransmissions. An address may also
	// change between responses, in which case the last one received wins.
	devices := make(map[string]string)
	for _, entry := range received {
		// entry.Host is a FQDN with a trailing dot; trim it for readability and matching.
		host := strings.TrimSuffix(entry.Host, ".")
		if !strings.HasPrefix(strings.ToLower(host), hostnamePrefix) {
			continue
		}
		// Only IPv4 addresses are used: the server listens on all interfaces, and
		// whether the device can reach it over IPv6 depends on the network, so a
		// device that only answers with an IPv6 address is skipped rather than
		// connected to in a way that may not work.
		if entry.AddrV4 == nil {
			log.Printf("mDNS found: name=%q host=%q without an IPv4 address, skipping", entry.Name, host)
			continue
		}
		log.Printf("mDNS found: name=%q host=%q addr=%v port=%d", entry.Name, host, entry.AddrV4, entry.Port)
		devices[host] = entry.AddrV4.String()
	}

	return devices, nil
}

// discoveryInterval is how often the supervisor browses mDNS for devices that are not
// connected.
const discoveryInterval = 30 * time.Second

// parseDeviceHosts splits the DEVICE_HOST value into one entry per device: comma
// separated, with surrounding spaces removed and empty entries dropped. Repeated
// entries are dropped as well, because each device gets exactly one connection
// goroutine and a second one to the same device would only be refused as a duplicate
// device name and retried forever.
func parseDeviceHosts(raw string) []string {
	seen := make(map[string]bool)
	var hosts []string
	for _, entry := range strings.Split(raw, ",") {
		host := strings.TrimSpace(entry)
		if host == "" || seen[host] {
			continue
		}
		seen[host] = true
		hosts = append(hosts, host)
	}
	return hosts
}

// connectDevice dials one device, runs handleConnection until the connection ends, and
// returns its result. onConnected is passed through to handleConnection.
func connectDevice(host string, onConnected func()) error {
	address := net.JoinHostPort(host, "6053")
	conn, err := net.Dial("tcp", address)
	if err != nil {
		return fmt.Errorf("dial %s: %w", address, err)
	}
	log.Printf("connected to %s", address)

	// The device-facing URLs depend on the local address, which may differ across
	// reconnections (e.g. if the network interface changes), and the reply URL also
	// depends on the device name, which is only known once the handshake has told
	// us who we are talking to. handleConnection builds them from the local IP.
	localIP := conn.LocalAddr().(*net.TCPAddr).IP.String()

	return handleConnection(conn, localIP, host, onConnected)
}

// connectForever connects to one configured device and keeps reconnecting to it for
// the life of the process, independently of every other device. A failed attempt is
// retried after a delay that doubles up to backoffMax; the delay resets once a
// connection has completed its handshake, so a healthy device that drops is retried
// promptly. A clean disconnect (the device asked us to leave) is retried at once.
func connectForever(host string) {
	backoff := backoffInitial
	attempt := 0

	for {
		attempt++
		log.Printf("connecting to %s (attempt %d)", host, attempt)

		err := connectDevice(host, func() {
			// Called once the handshake has completed, so the device is reachable
			// and the next failure, whenever it comes, should start from the minimum
			// delay again.
			backoff = backoffInitial
		})
		if err != nil {
			log.Printf("connection to %s ended with error (attempt %d): %v", host, attempt, err)
			log.Printf("retrying %s in %v", host, backoff)
			time.Sleep(backoff)
			backoff = min(backoff*2, backoffMax)
			continue
		}

		// Clean disconnect (DisconnectRequest from device): reconnect immediately.
		// Backoff was already reset when the read loop started.
		log.Printf("connection to %s closed cleanly, reconnecting immediately", host)
	}
}

// superviseDiscoveredDevices browses mDNS every discoveryInterval, plus the 5 seconds a
// browse listens for answers, and hands each device
// it finds that is not connected to its own goroutine, which connects to the address
// found by that browse once and exits when the connection ends. Nothing reconnects a
// device between browses: when its goroutine exits it leaves the connected set, and the
// next browse reconnects it at whatever address it then answers with.
func superviseDiscoveredDevices() {
	connected := make(map[string]bool)
	var connectedMutex sync.Mutex

	// claim marks host as connected unless it already is, and reports whether it did.
	claim := func(host string) bool {
		connectedMutex.Lock()
		defer connectedMutex.Unlock()
		if connected[host] {
			return false
		}
		connected[host] = true
		return true
	}
	release := func(host string) {
		connectedMutex.Lock()
		delete(connected, host)
		connectedMutex.Unlock()
	}

	for {
		devices, err := discoverVoicePEs()
		if err != nil {
			log.Printf("device discovery: %v", err)
		}
		if len(devices) == 0 {
			// An empty list after a failed browse is the same situation as one after a
			// successful browse that found nothing, so both are reported the same way.
			log.Printf("device discovery found no devices, waiting %v", discoveryInterval)
		}
		for host, address := range devices {
			if !claim(host) {
				continue
			}
			go func() {
				defer release(host)
				log.Printf("connecting to discovered device %s at %s", host, address)
				if err := connectDevice(address, nil); err != nil {
					log.Printf("connection to discovered device %s ended with error: %v", host, err)
				} else {
					log.Printf("connection to discovered device %s closed cleanly", host)
				}
			}()
		}
		time.Sleep(discoveryInterval)
	}
}

// liveDeviceNames holds the name of every device that currently has a connection. Device
// names key the per-device TTS replies, so two live connections must never share one:
// the second would overwrite the first device's reply and play it on the wrong device.
// Protected by liveDeviceNamesMutex.
var liveDeviceNames = make(map[string]bool)
var liveDeviceNamesMutex sync.Mutex

// reserveDeviceName adds name to the set of live device names and reports whether it
// did so, which it does not if the name is already live.
func reserveDeviceName(name string) bool {
	liveDeviceNamesMutex.Lock()
	defer liveDeviceNamesMutex.Unlock()
	if liveDeviceNames[name] {
		return false
	}
	liveDeviceNames[name] = true
	return true
}

// releaseDeviceName removes name from the set of live device names.
func releaseDeviceName(name string) {
	liveDeviceNamesMutex.Lock()
	delete(liveDeviceNames, name)
	liveDeviceNamesMutex.Unlock()
}

func main() {
	// Parse CLI flags before anything else so that -shortcuts, -record-dir, and
	// -settings are available during startup.
	flag.StringVar(&shortcutsFilePath, "shortcuts", "", "path to shortcuts JSON file ([regex, url] pairs)")
	flag.StringVar(&backendsFilePath, "backends", "", "path to chat backends JSON file")
	flag.StringVar(&recordDir, "record-dir", "", "path to directory for recording utterances as WAV files")
	flag.StringVar(&settingsFilePath, "settings", "settings.json", "path to settings JSON file")
	flag.Parse()

	// Apply settings in precedence order: hardcoded defaults → env vars → settings file.
	// If the settings file doesn't exist, create it with the current values so future
	// runs can edit it directly.
	currentSettings = settings{
		SttLanguage: "en",
		TtsSpeed:    1.0,
	}

	if language := os.Getenv("STT_LANGUAGE"); language != "" {
		currentSettings.SttLanguage = language
	}
	if speedStr := os.Getenv("TTS_SPEED"); speedStr != "" {
		speed, err := strconv.ParseFloat(speedStr, 64)
		if err != nil {
			log.Fatalf("parse TTS_SPEED=%q: %v", speedStr, err)
		}
		currentSettings.TtsSpeed = speed
	}

	if _, err := os.Stat(settingsFilePath); os.IsNotExist(err) {
		if err := saveSettings(settingsFilePath, currentSettings); err != nil {
			log.Fatalf("create settings file %s: %v", settingsFilePath, err)
		}
		log.Printf("created settings file: %s", settingsFilePath)
	} else if err != nil {
		log.Fatalf("stat settings file %s: %v", settingsFilePath, err)
	} else {
		data, err := os.ReadFile(settingsFilePath)
		if err != nil {
			log.Fatalf("read settings file %s: %v", settingsFilePath, err)
		}
		var fileSettings settings
		if err := json.Unmarshal(data, &fileSettings); err != nil {
			log.Fatalf("parse settings file %s: %v", settingsFilePath, err)
		}
		currentSettings = fileSettings
		if currentSettings.SttLanguage == "" {
			currentSettings.SttLanguage = "en"
		}
		if currentSettings.TtsSpeed == 0 {
			currentSettings.TtsSpeed = 1.0
		}
		log.Printf("loaded settings from %s (stt_language=%s, tts_speed=%.2f)", settingsFilePath, currentSettings.SttLanguage, currentSettings.TtsSpeed)
	}

	// Validate required env vars before starting anything. These are permanent failures
	// that cannot be recovered by retrying, so log.Fatalf is appropriate here.
	apiPassword = os.Getenv("API_PASSWORD")
	if apiPassword == "" {
		log.Fatalf("API_PASSWORD environment variable is required")
	}

	// The status dashboard reports whether the two secrets are set and which Soniox
	// region and voice are configured, even when the service using them is off. Only
	// their presence is kept, never the secret values.
	statusSonioxAPIKeySet = os.Getenv("SONIOX_API_KEY") != ""
	homeCommandURL = os.Getenv("HOME_COMMAND_URL")
	statusHomeCommandURLSet = homeCommandURL != ""
	statusSonioxRegion = os.Getenv("SONIOX_REGION")
	if statusSonioxRegion == "" {
		statusSonioxRegion = "us"
	}
	statusSonioxVoice = os.Getenv("SONIOX_VOICE")
	if statusSonioxVoice == "" {
		statusSonioxVoice = "Sebastian"
	}

	catalogueURL := os.Getenv("HOME_COMMAND_CATALOGUE_URL")
	if catalogueURL == "" {
		catalogueURL = defaultHomeCommandCatalogueURL
	}
	loadedCatalogue, err := loadHomeCommandCatalogue(catalogueURL)
	if err != nil {
		log.Printf("home command catalogue unavailable: %v; home commands disabled", err)
		homeCatalogue = nil
	} else {
		homeCatalogue = loadedCatalogue
		log.Printf("loaded home command catalogue (%d forms)", len(homeCatalogue.Commands))
	}
	if homeCommandURL == "" {
		log.Printf("HOME_COMMAND_URL is not set; home commands disabled")
		homeCatalogue = nil
	}

	// In recording mode the Soniox credentials and chat backends are unused, so we skip
	// them.
	if recordDir == "" {
		if backendsFilePath == "" {
			log.Fatalf("-backends flag is required outside recording mode")
		}
		loadedBackends, err := loadBackends(backendsFilePath)
		if err != nil {
			log.Fatalf("load backends from %s: %v", backendsFilePath, err)
		}
		activeBackends = loadedBackends
		log.Printf("loaded chat backends from %s (default=%s)", backendsFilePath, activeBackends.Default.Name)
		if activeBackends.usesTools() {
			if homeCatalogue != nil {
				log.Printf("home tools enabled")
			} else {
				log.Printf("home tools disabled")
			}
			symphonyBaseURL = os.Getenv("SYMPHONY_BASE_URL")
			symphonyAPIToken = os.Getenv("SYMPHONY_API_TOKEN")
			if symphonyConfigured() {
				log.Printf("Symphony tools enabled")
			} else {
				log.Printf("Symphony tools disabled: SYMPHONY_BASE_URL and SYMPHONY_API_TOKEN must both be set")
			}
			anthropicAPIKey = os.Getenv("ANTHROPIC_API_KEY")
			anthropicModel = os.Getenv("ANTHROPIC_MODEL")
			if strings.TrimSpace(anthropicModel) == "" {
				anthropicModel = defaultAnthropicModel
			}
			anthropicBaseURL = os.Getenv("ANTHROPIC_BASE_URL")
			if strings.TrimSpace(anthropicBaseURL) == "" {
				anthropicBaseURL = defaultAnthropicBaseURL
			}
			if claudeConfigured() {
				log.Printf("Claude tools enabled (model=%s)", anthropicModelID())
			} else {
				log.Printf("Claude tools disabled: ANTHROPIC_API_KEY is not set")
			}
		}

		if activeBackends.usesSoniox() {
			sonioxAPIKey = os.Getenv("SONIOX_API_KEY")
			if sonioxAPIKey == "" {
				log.Fatalf("SONIOX_API_KEY environment variable is required")
			}
			region := statusSonioxRegion
			sonioxVoice = statusSonioxVoice
			sttHost, ttsHost, err := sonioxHosts(region)
			if err != nil {
				log.Fatalf("%v", err)
			}
			sonioxSTTEndpoint = "wss://" + sttHost + "/transcribe-websocket"
			sonioxTTSEndpoint = "https://" + ttsHost + "/tts"
			log.Printf("Soniox: region=%s voice=%s", region, sonioxVoice)
		} else {
			log.Printf("Soniox: not configured (all device backends use Gemini Live)")
		}
	} else {
		if err := os.MkdirAll(recordDir, 0o755); err != nil {
			log.Fatalf("create record directory %s: %v", recordDir, err)
		}
		// Resume numbering from the highest existing <digits>.wav so we never
		// overwrite recordings from a previous run. The glob approach only handles
		// a fixed number of digits, so we use ReadDir and parse each stem instead.
		entries, err := os.ReadDir(recordDir)
		if err != nil {
			log.Fatalf("read record directory %s: %v", recordDir, err)
		}
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasSuffix(name, ".wav") {
				continue
			}
			if n, err := strconv.Atoi(strings.TrimSuffix(name, ".wav")); err == nil && n > recordingFileCounter {
				recordingFileCounter = n
			}
		}
		log.Printf("recording mode active: utterances will be saved to %s (starting at %03d.wav)", recordDir, recordingFileCounter+1)
	}

	if shortcutsFilePath != "" {
		if _, err := os.Stat(shortcutsFilePath); os.IsNotExist(err) {
			// Create an empty shortcuts file so the user has a valid starting point.
			if err := os.WriteFile(shortcutsFilePath, []byte("[]\n"), 0o644); err != nil {
				log.Fatalf("create shortcuts file %s: %v", shortcutsFilePath, err)
			}
			log.Printf("created empty shortcuts file: %s", shortcutsFilePath)
		} else {
			loaded, err := loadShortcuts(shortcutsFilePath)
			if err != nil {
				log.Fatalf("load shortcuts from %s: %v", shortcutsFilePath, err)
			}
			shortcutsMutex.Lock()
			shortcuts = loaded
			shortcutsMutex.Unlock()
			log.Printf("loaded %d shortcut(s) from %s", len(shortcuts), shortcutsFilePath)
		}

		// Register CRUD endpoints only when shortcuts are enabled. The /shortcuts/
		// prefix handler covers PUT and DELETE (which include an index), while the
		// exact /shortcuts match covers GET and POST.
		http.HandleFunc("/shortcuts/", handleShortcutsWithIndex)
		http.HandleFunc("/shortcuts", handleShortcuts)
		log.Printf("shortcuts CRUD API enabled at /shortcuts")
	}

	// Register the settings API unconditionally so it is always available regardless of
	// whether shortcuts or recording mode are enabled.
	http.HandleFunc("/settings", handleSettings)
	log.Printf("settings API enabled at /settings")

	// The read-only status dashboard is always available, behind the same Basic Auth as
	// the settings API.
	http.HandleFunc("/", handleStatus)
	log.Printf("status dashboard enabled at /")

	// Serve tone.wav and error.wav from the working directory so the device can fetch them
	// via its media player. The Content-Type header is set explicitly because http.ServeFile
	// may sniff the wrong type for some WAV files.
	http.HandleFunc("/tone.wav", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/wav")
		http.ServeFile(w, r, "tone.wav")
	})
	http.HandleFunc("/error.wav", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/wav")
		http.ServeFile(w, r, "error.wav")
	})
	// /tts/<device-name>.mp3 streams the TTS audio pending for that device's most recent
	// reply. A ServeMux wildcard must span a whole path segment, so the pattern cannot
	// include the ".mp3" suffix; handleTTSAudio checks for it instead.
	//
	// The stream is opened before the device is told to fetch this URL, so a race
	// between write and read is not possible in normal operation; the mutex guards
	// against any edge cases.
	//
	// Caveat: the Home Assistant Voice PE (ESPHome media player) has not been tested
	// with a chunked /tts/<device-name>.mp3 response. If HAVPE playback breaks, look here
	// first.
	http.HandleFunc("/tts/{file}", handleTTSAudio)
	// /live/<token>.wav streams a Gemini Live session's continuous 24 kHz mono WAV
	// playback. Tokens are random and single-use, and are removed when fetched or when
	// the session ends.
	http.HandleFunc("/live/{file}", handleLiveAudio)
	go func() {
		// An address without a host listens on every interface, IPv4 and IPv6 alike;
		// binding to 0.0.0.0 would leave out the IPv6 ones.
		listenAddress := fmt.Sprintf(":%d", httpPort)
		log.Printf("starting HTTP server on %s", listenAddress)
		if err := http.ListenAndServe(listenAddress, nil); err != nil {
			log.Fatalf("HTTP server: %v", err)
		}
	}()

	// Load the model once before connecting so that a missing or unusable model stops
	// the server at startup, as it always has. The per-connection detectors would only
	// report the same failure as a connection error, which the connection loops retry
	// forever. The library also leaks the native resources it had created when
	// NewDetector fails partway, so a failing model must not be retried.
	startupDetector, err := newVADDetector()
	if err != nil {
		log.Fatalf("%v", err)
	}
	if err := destroyVADDetector(startupDetector); err != nil {
		log.Printf("destroy startup VAD detector: %v", err)
	}

	// Each device gets its own connection goroutine, so one device being unreachable
	// or dropping never affects the others. With DEVICE_HOST set the devices are the
	// listed hosts and each reconnects on its own; without it, devices are found by
	// mDNS and are reconnected whenever a browse finds them missing.
	hosts := parseDeviceHosts(os.Getenv("DEVICE_HOST"))
	switch {
	case len(hosts) > 0:
		log.Printf("using DEVICE_HOST=%v", hosts)
		for _, host := range hosts {
			statusAddHost(host)
			go connectForever(host)
		}
	default:
		go superviseDiscoveredDevices()
	}

	// Everything runs in goroutines from here on; main must not return, or the
	// process would exit while they are working.
	select {}
}

// endTurnIfNoAudio ends a pipeline run that has been active for longer than noAudioTimeout
// without receiving any audio. It is checked before each message is dispatched so a first
// audio chunk arriving after the timeout is seen as audio for an inactive pipeline and
// ignored. Recording mode uses the same vadStartSent flag, so it is covered as well.
func endTurnIfNoAudio(writer io.Writer, pipeline *pipelineState) error {
	if !pipeline.active || pipeline.live != nil || pipeline.vadStartSent || !pipeline.firstAudioTime.IsZero() {
		return nil
	}
	elapsed := time.Since(pipeline.startTime)
	if elapsed <= noAudioTimeout {
		return nil
	}
	log.Printf("no audio received in %v after starting pipeline, ending turn", elapsed)
	closeSTTWorker(pipeline)
	*pipeline = pipelineState{}
	// RUN_END alone returns the device to idle, as for a run that heard no speech, so the
	// user gets no error announcement for a failure they can do nothing about.
	return sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_END, nil)
}

// handleConnection performs the ESPHome handshake and then runs the main read loop until
// the connection ends. It returns nil on a clean disconnect (DisconnectRequest) and a
// non-nil error on any failure (dial error, handshake failure, read timeout, etc.).
// localIP is the address the device should fetch audio from; the device-facing URLs are
// built here because the reply URL embeds the device name learned during the handshake.
// address is the host or IP this connection was dialed at, shown on the status dashboard.
// onConnected is called once the handshake completes and the read loop starts; the caller
// uses this to reset the reconnect backoff, and may pass nil when it has no use for it.
// The caller is responsible for retrying.
func handleConnection(conn net.Conn, localIP string, address string, onConnected func()) error {
	defer conn.Close()

	// done is closed when handleConnection returns, signalling the ping goroutine to exit.
	done := make(chan struct{})
	var closeDoneOnce sync.Once
	closeDone := func() { closeDoneOnce.Do(func() { close(done) }) }
	defer closeDone()

	// lw serialises all writes to conn. The read loop and the ping goroutine both write
	// to the same TCP connection, so without this mutex their frame bytes would interleave.
	lw := &lockedWriter{conn: conn}

	// bufio.Reader is required so that ReadFrame can use it as an io.ByteReader
	// for varint decoding without wrapping it again internally.
	reader := bufio.NewReader(conn)

	// Perform the handshake before entering the read loop. The device may send
	// PingRequest at any point during the handshake; readHandshakeResponse handles
	// those transparently.

	// Step 1: client sends HelloRequest to identify itself.
	if err := sendMessage(lw, messageTypeHelloRequest, &api.HelloRequest{
		ClientInfo:      "esphome-go-server",
		ApiVersionMajor: 1,
		ApiVersionMinor: 10,
	}); err != nil {
		return fmt.Errorf("send HelloRequest: %w", err)
	}

	// Step 2: device replies with HelloResponse.
	helloData, err := readHandshakeResponse(conn, lw, reader, messageTypeHelloResponse)
	if err != nil {
		return fmt.Errorf("hello handshake: %w", err)
	}
	var helloResponse api.HelloResponse
	if err := proto.Unmarshal(helloData, &helloResponse); err != nil {
		return fmt.Errorf("unmarshal HelloResponse: %w", err)
	}
	log.Printf("HelloResponse: server_info=%q name=%q api_version=%d.%d",
		helloResponse.GetServerInfo(), helloResponse.GetName(),
		helloResponse.GetApiVersionMajor(), helloResponse.GetApiVersionMinor())

	// Step 3: client requests device info.
	// Authentication (message IDs 3-4) was removed in ESPHome 2026.1.0; sending
	// AuthenticationRequest causes the handshake to hang because the device never
	// replies with AuthenticationResponse.
	if err := sendMessage(lw, messageTypeDeviceInfoRequest, &api.DeviceInfoRequest{}); err != nil {
		return fmt.Errorf("send DeviceInfoRequest: %w", err)
	}

	// Step 4: device replies with DeviceInfoResponse.
	deviceInfoData, err := readHandshakeResponse(conn, lw, reader, messageTypeDeviceInfoResponse)
	if err != nil {
		return fmt.Errorf("device info handshake: %w", err)
	}
	var deviceInfoResponse api.DeviceInfoResponse
	if err := proto.Unmarshal(deviceInfoData, &deviceInfoResponse); err != nil {
		return fmt.Errorf("unmarshal DeviceInfoResponse: %w", err)
	}
	log.Printf("DeviceInfoResponse: name=%q model=%q voice_assistant_feature_flags=%d",
		deviceInfoResponse.GetName(), deviceInfoResponse.GetModel(), deviceInfoResponse.GetVoiceAssistantFeatureFlags())

	// deviceName is the ESPHome name from HelloResponse, used as the key that tells
	// devices apart: it identifies this connection's pending TTS reply and the device's
	// chat backend. The two name fields can differ on devices that set a friendly name,
	// so the same field must be used for everything.
	deviceName := helloResponse.GetName()
	if deviceName == "" {
		return fmt.Errorf("device reported an empty name in HelloResponse")
	}
	// connection exists from here on, before the rest of the handshake, because the
	// entity list read during the handshake names the media player it keeps track of.
	connection := &connectionState{
		deviceName:                 deviceName,
		backend:                    activeBackends.backendForDevice(deviceName),
		voiceAssistantFeatureFlags: deviceInfoResponse.GetVoiceAssistantFeatureFlags(),
	}
	if connection.backend != nil && connection.backend.Live && !connection.supportsLiveSession() {
		return fmt.Errorf("device %q uses Gemini Live backend %q but its firmware does not support live sessions (voice_assistant_feature_flags=%d, missing feature %d); flash the live-capable Voice PE firmware",
			deviceName, connection.backend.Name, connection.voiceAssistantFeatureFlags,
			uint32(api.VoiceAssistantFeature_VOICE_ASSISTANT_FEATURE_LIVE_SESSION))
	}
	// Another live connection with the same name would take over that device's TTS
	// replies, so this connection is refused instead. The caller reconnects later,
	// by which time the other connection may have gone.
	if !reserveDeviceName(deviceName) {
		return fmt.Errorf("device name %q is already connected, refusing this connection", deviceName)
	}
	defer releaseDeviceName(deviceName)
	// The dashboard only reports the device as connected once the whole handshake has
	// succeeded, so a connection that fails during detector setup, entity discovery or
	// subscription is never shown as connected. The deferred disconnect therefore only
	// marks the device lost when it was published as connected.
	statusPublished := false
	defer func() {
		if statusPublished {
			statusDeviceDisconnected(deviceName)
		}
	}()

	// The VAD detector is created per connection because it carries RNN state for the
	// audio it has scored and therefore cannot be shared between devices. Creating it
	// here rather than at startup means a model that fails to load is reported per
	// connection attempt and ends that attempt instead of the process.
	detector, err := newVADDetector()
	if err != nil {
		return err
	}
	defer func() {
		if err := destroyVADDetector(detector); err != nil {
			log.Printf("destroy VAD detector: %v", err)
		}
	}()
	connection.detector = detector

	// JoinHostPort brackets an IPv6 local address, which pasting the pieces together
	// with ":" would not, and leaves an IPv4 one as it is.
	baseURL := "http://" + net.JoinHostPort(localIP, strconv.Itoa(httpPort))
	connection.baseURL = baseURL
	ttsURL := baseURL + "/tone.wav"
	errorURL := baseURL + "/error.wav"
	ttsResponseURL := baseURL + "/tts/" + url.PathEscape(deviceName) + ".mp3"
	log.Printf("TTS tone URL: %s", ttsURL)
	log.Printf("TTS error URL: %s", errorURL)
	log.Printf("TTS response URL: %s", ttsResponseURL)

	// Step 5: client requests entity list; device sends multiple ListEntities* messages
	// followed by ListEntitiesDoneResponse (ID 19).
	if err := sendMessage(lw, messageTypeListEntitiesRequest, &api.ListEntitiesRequest{}); err != nil {
		return fmt.Errorf("send ListEntitiesRequest: %w", err)
	}
	if err := drainEntityList(conn, lw, reader, connection); err != nil {
		return fmt.Errorf("entity list: %w", err)
	}

	// Step 6: subscribe to state updates and voice assistant events.
	if err := sendMessage(lw, messageTypeSubscribeStatesRequest, &api.SubscribeStatesRequest{}); err != nil {
		return fmt.Errorf("send SubscribeStatesRequest: %w", err)
	}
	// flags=1 requests API audio streaming (audio sent over the API connection, not UDP).
	if err := sendMessage(lw, messageTypeSubscribeVoiceAssistantRequest, &api.SubscribeVoiceAssistantRequest{
		Subscribe: true,
		Flags:     1,
	}); err != nil {
		return fmt.Errorf("send SubscribeVoiceAssistantRequest: %w", err)
	}

	// Handshake complete: notify the caller that the connection is healthy so it can
	// reset the reconnect backoff. This must happen before the read loop so that even
	// a connection that drops immediately after the handshake resets the backoff.
	log.Printf("handshake complete, entering read loop")
	backendName := ""
	if connection.backend != nil {
		backendName = connection.backend.Name
	}
	statusDeviceConnected(deviceName, address, backendName)
	statusPublished = true
	if onConnected != nil {
		onConnected()
	}

	// Start the ping goroutine after the handshake so that the device knows we are
	// alive even during long silences (e.g. no voice activity). The goroutine exits
	// when done is closed (i.e. when handleConnection returns). Write errors from the
	// ping goroutine are not propagated back here; the read loop will detect the dead
	// connection via its read deadline and return an error naturally.
	go func() {
		ticker := time.NewTicker(pingInterval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if err := sendMessage(lw, messageTypePingRequest, &api.PingRequest{}); err != nil {
					log.Printf("ping goroutine: send PingRequest: %v", err)
					// Close the connection so the read loop unblocks and returns
					// promptly rather than waiting up to readDeadline in a state
					// where pings can no longer be sent.
					conn.Close()
					return
				}
			}
		}
	}()

	var pipeline pipelineState

	// A live session and its playback URL must not outlive the connection or a replaced
	// run. Stop the ping writer and close the device socket before tearing down the live
	// run, so a concurrently finishing run cannot write stale events to the device.
	defer func() {
		closeDone()
		conn.Close()
		connection.liveMutex.Lock()
		connection.connectionClosing = true
		run := connection.activeLive
		connection.activeLive = nil
		connection.liveMutex.Unlock()
		if run != nil {
			run.cleanup()
		}
		if pipeline.live != nil {
			pipeline.live.cleanup()
		}
	}()
	defer closeSTTWorker(&pipeline)

	// A reply the device was told to fetch but never did before the connection ended
	// would otherwise stay open until this device's next reply replaced it.
	defer func() { discardPendingTTSStream(deviceName, connection.publishedTTSStream) }()

	// Conversation history belongs to the connection and must not carry over to a
	// reconnected device, which starts a fresh conversation.
	defer connection.clearHistory()

	for {
		messageType, data, err := readFrameWithDeadline(conn, reader)
		if err != nil {
			if err == io.EOF {
				log.Println("connection closed by device")
			} else {
				log.Printf("read frame: %v", err)
			}
			return err
		}

		// A VoiceAssistantRequest replaces or cancels the run itself, so the check is
		// skipped for it: sending RUN_END for the stale run just before a new start=true
		// would reach the device after its new request and stop the new run.
		if messageType != messageTypeVoiceAssistantRequest {
			if err := endTurnIfNoAudio(lw, &pipeline); err != nil {
				return err
			}
		}

		switch messageType {
		case messageTypePingRequest:
			if err := handlePingRequest(lw); err != nil {
				return err
			}
		case messageTypePingResponse:
			// No-op: this is the device's reply to our proactive PingRequest.
		case messageTypeDisconnectRequest:
			// Best-effort: send DisconnectResponse, but ignore write errors since we're
			// closing the connection regardless.
			handleDisconnectRequest(lw)
			return nil
		case messageTypeVoiceAssistantRequest:
			if err := handleVoiceAssistantRequest(lw, data, &pipeline, connection); err != nil {
				return err
			}
		case messageTypeVoiceAssistantAudio:
			if err := handleVoiceAssistantAudio(lw, data, &pipeline, connection, ttsURL, errorURL, ttsResponseURL); err != nil {
				return err
			}
		case messageTypeMediaPlayerStateResponse:
			connection.handleMediaPlayerState(data)
		default:
			log.Printf("ignoring message type %d", messageType)
		}
	}
}

// readFrameWithDeadline sets the read deadline and then reads one frame. The deadline
// must be set right before the read, not after the previous one: the read loop blocks
// inside runPipelineResponse while the reply and TTS run, and a deadline set after
// the previous read would expire during a long run, so the next read would fail at once
// and drop a healthy connection.
func readFrameWithDeadline(conn net.Conn, reader *bufio.Reader) (uint32, []byte, error) {
	if err := conn.SetReadDeadline(time.Now().Add(readDeadline)); err != nil {
		return 0, nil, fmt.Errorf("set read deadline: %w", err)
	}
	return ReadFrame(reader)
}

// readHandshakeResponse reads frames from reader until a frame with the expected message
// type is received. It returns the body bytes of that frame.
//
// PingRequest frames are answered transparently. Any other unexpected frame type is logged
// and skipped rather than treated as an error, because the device may send state updates or
// service requests at any point during the handshake.
func readHandshakeResponse(conn net.Conn, writer io.Writer, reader *bufio.Reader, expectedType uint32) ([]byte, error) {
	for {
		messageType, data, err := readFrameWithDeadline(conn, reader)
		if err != nil {
			return nil, fmt.Errorf("reading frame (expected type %d): %w", expectedType, err)
		}
		if messageType == messageTypePingRequest {
			if err := handlePingRequest(writer); err != nil {
				return nil, err
			}
			continue
		}
		if messageType != expectedType {
			log.Printf("readHandshakeResponse: skipping unexpected message type %d while waiting for type %d", messageType, expectedType)
			continue
		}
		return data, nil
	}
}

// drainEntityList reads frames until ListEntitiesDoneResponse (ID 19) is received,
// responding to PingRequest frames along the way. Entity list frames are logged and
// ignored, except for the media player: its key is kept in connection, because the
// volume commands and the volume state messages refer to the player by key. The first
// media player is the one kept if a device lists several.
func drainEntityList(conn net.Conn, writer io.Writer, reader *bufio.Reader, connection *connectionState) error {
	for {
		messageType, data, err := readFrameWithDeadline(conn, reader)
		if err != nil {
			return fmt.Errorf("reading entity list frame: %w", err)
		}
		if messageType == messageTypePingRequest {
			if err := handlePingRequest(writer); err != nil {
				return err
			}
			continue
		}
		if messageType == messageTypeListEntitiesMediaPlayerResponse {
			var player api.ListEntitiesMediaPlayerResponse
			if err := proto.Unmarshal(data, &player); err != nil {
				log.Printf("unmarshal ListEntitiesMediaPlayerResponse: %v", err)
				continue
			}
			if connection.mediaPlayerKey != 0 {
				log.Printf("device listed several media players, keeping %d and ignoring %q",
					connection.mediaPlayerKey, player.GetObjectId())
				continue
			}
			connection.mediaPlayerKey = player.GetKey()
			log.Printf("media player: name=%q object_id=%q key=%d", player.GetName(), player.GetObjectId(), connection.mediaPlayerKey)
			continue
		}
		if messageType == messageTypeListEntitiesDoneResponse {
			log.Printf("ListEntitiesDoneResponse received")
			return nil
		}
		log.Printf("ignoring entity list message type %d", messageType)
	}
}

// lockedWriter wraps a net.Conn with a mutex so that concurrent goroutines (the read
// loop and the ping goroutine) never interleave partial frame writes on the same TCP
// connection. All writes go through this type; reads use the underlying net.Conn directly.
type lockedWriter struct {
	conn net.Conn
	mu   sync.Mutex
}

func (lw *lockedWriter) Write(p []byte) (int, error) {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	if err := lw.conn.SetWriteDeadline(time.Now().Add(writeDeadline)); err != nil {
		return 0, err
	}
	return lw.conn.Write(p)
}

func sendMessage(writer io.Writer, messageType uint32, message proto.Message) error {
	data, err := proto.Marshal(message)
	if err != nil {
		return fmt.Errorf("marshal message type %d: %w", messageType, err)
	}
	if err := WriteFrame(writer, messageType, data); err != nil {
		return fmt.Errorf("write frame type %d: %w", messageType, err)
	}
	return nil
}

func handlePingRequest(writer io.Writer) error {
	return sendMessage(writer, messageTypePingResponse, &api.PingResponse{})
}

func handleDisconnectRequest(writer io.Writer) {
	log.Printf("DisconnectRequest received, sending DisconnectResponse and closing")
	// Ignore the error: we are closing the connection regardless of whether the
	// response was delivered.
	_ = sendMessage(writer, messageTypeDisconnectResponse, &api.DisconnectResponse{})
}

// handleVoiceAssistantRequest handles message type 90. When start=true it begins a new
// pipeline run: resets the pipeline state, records the start time, sends
// VoiceAssistantResponse with port=0 (API audio mode), and sends the RUN_START and
// STT_START events. When start=false the device has cancelled the run; we just reset state.
func handleVoiceAssistantRequest(writer io.Writer, data []byte, pipeline *pipelineState, connection *connectionState) error {
	var request api.VoiceAssistantRequest
	if err := proto.Unmarshal(data, &request); err != nil {
		log.Printf("unmarshal VoiceAssistantRequest: %v", err)
		// The request is unusable, but any worker from the previous run still owns a
		// socket and goroutines, so stop it before clearing the state that references it.
		closeSTTWorker(pipeline)
		*pipeline = pipelineState{}
		return nil
	}

	if !request.GetStart() {
		log.Printf("VoiceAssistantRequest start=false: pipeline cancelled by device, resetting state")
		if pipeline.live != nil {
			// end() sends RUN_END only if this run is still active; a trailing start=false
			// after the server already ended the run must not send a duplicate event.
			pipeline.live.end(true, "")
			*pipeline = pipelineState{}
			return nil
		}
		// Stop the worker before zeroing the struct so its socket and goroutines do not
		// outlive the run.
		closeSTTWorker(pipeline)
		*pipeline = pipelineState{}
		// The device may be stuck in AWAITING_RESPONSE or another non-idle state after
		// sending start=false. Sending RUN_END ensures its state machine reaches IDLE and
		// the on_end trigger fires to reset LEDs.
		return sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_END, nil)
	}

	log.Printf("VoiceAssistantRequest start=true: beginning pipeline run (wake_word=%q flags=%d)",
		request.GetWakeWordPhrase(), request.GetFlags())

	if connection.backend != nil && connection.backend.Live {
		if !connection.supportsLiveSession() {
			log.Printf("VoiceAssistantRequest start=true for device %q: Gemini Live backend %q requires live-capable firmware (voice_assistant_feature_flags=%d)",
				connection.deviceName, connection.backend.Name, connection.voiceAssistantFeatureFlags)
			*pipeline = pipelineState{}
			return sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_END, nil)
		}
		// The pinned Voice PE firmware sends wake_word_phrase from the local wake word
		// action. No server path sends VoiceAssistantAnnounceRequest/start_conversation,
		// so a start without a wake phrase is a button or remote start, not a local wake,
		// and must not open a Live session.
		if strings.TrimSpace(request.GetWakeWordPhrase()) == "" {
			log.Printf("VoiceAssistantRequest start=true for device %q rejected: Gemini Live requires a local wake phrase", connection.deviceName)
			return sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_END, nil)
		}
		// The device can start a new run without cancelling the previous one, so stop any
		// worker still attached to the old run before overwriting the state. A replaced
		// live run is detached and cleaned up without sending a stale RUN_END.
		closeSTTWorker(pipeline)
		if old := connection.detachActiveLive(); old != nil {
			old.cleanup()
		}
		*pipeline = pipelineState{active: true, startTime: time.Now()}
		run, err := createLiveRun(connection, writer, connection.backend, connection.deviceName)
		if err != nil {
			log.Printf("start Gemini Live session for device %q: %v", connection.deviceName, err)
			*pipeline = pipelineState{}
			return sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_END, nil)
		}
		connection.liveMutex.Lock()
		connection.activeLive = run
		connection.liveMutex.Unlock()
		if err := sendMessage(writer, messageTypeVoiceAssistantResponse, &api.VoiceAssistantResponse{Port: 0}); err != nil {
			run.end(false, "")
			return err
		}
		if err := sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_START, []*api.VoiceAssistantEventData{
			{Name: "url", Value: run.url},
			{Name: "live", Value: "1"},
		}); err != nil {
			run.end(false, "")
			return err
		}
		pipeline.live = run
		statusRecordWake(connection.deviceName)
		run.startMonitor()
		log.Printf("Gemini Live session started for device %q backend=%s", connection.deviceName, connection.backend.Name)
		return nil
	}

	closeSTTWorker(pipeline)
	if old := connection.detachActiveLive(); old != nil {
		old.cleanup()
	}
	*pipeline = pipelineState{
		active:            true,
		startTime:         time.Now(),
		transcriptChannel: make(chan string, 1),
	}
	statusRecordWake(connection.deviceName)

	// Reset the VAD detector state so that state from a previous pipeline run does not
	// bleed into the new one.
	if err := connection.detector.Reset(); err != nil {
		log.Printf("reset VAD detector: %v", err)
	}

	// Start the Soniox realtime STT WebSocket in the background: the device does not
	// open its microphone until it receives VoiceAssistantResponse below, so dialing
	// synchronously here would lose whatever the user says while the dial completes.
	// Recording mode does not use the WebSocket (it saves WAV files instead), so we
	// skip this when recordDir is set. We also skip when Soniox has no key, which
	// happens in tests where main() is never called.
	if recordDir == "" && sonioxAPIKey != "" {
		pipeline.sttWorker = startSTTWorker(sonioxSTTEndpoint, sonioxAPIKey, pipeline.transcriptChannel)
	}

	// port=0 tells the device to stream audio over the API connection rather than UDP.
	if err := sendMessage(writer, messageTypeVoiceAssistantResponse, &api.VoiceAssistantResponse{Port: 0}); err != nil {
		return err
	}

	if err := sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_START, nil); err != nil {
		return err
	}
	return sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_STT_START, nil)
}

// sttAudioItem is one queued instruction for the STT worker: either a PCM chunk to
// forward, or a commit that finalizes transcription. The queue is FIFO, so a commit is
// always written after every chunk queued before it.
type sttAudioItem struct {
	audioData []byte
	commit    bool
}

// sttWorker streams pipeline audio to the Soniox realtime STT WebSocket from its own
// goroutine, so handleVoiceAssistantRequest can answer the device immediately. It owns
// the dial, the socket, and the ordering of audio chunks; the read side stays in
// readSonioxSTTMessages. Cancelling stops the worker and closes the socket whether the
// dial is still running or has completed.
type sttWorker struct {
	sttURL            string
	apiKey            string
	transcriptChannel chan string
	audioChannel      chan sttAudioItem
	cancel            context.CancelFunc
}

// startSTTWorker starts dialing the STT WebSocket in the background and returns the
// worker that the rest of the pipeline sends audio to.
func startSTTWorker(sttURL string, apiKey string, transcriptChannel chan string) *sttWorker {
	ctx, cancel := context.WithCancel(context.Background())
	worker := &sttWorker{
		sttURL:            sttURL,
		apiKey:            apiKey,
		transcriptChannel: transcriptChannel,
		audioChannel:      make(chan sttAudioItem, sttAudioQueueSize),
		cancel:            cancel,
	}
	go worker.run(ctx)
	return worker
}

// run dials the WebSocket, starts the reader, sends the session configuration, and writes
// queued audio in order until the worker is cancelled or a write fails.
func (worker *sttWorker) run(ctx context.Context) {
	headers := http.Header{}
	// Soniox accepts the key only as a bearer token on the connection; putting it in
	// the start message is deprecated and will be refused from January 2027.
	headers.Set("Authorization", "Bearer "+worker.apiKey)
	dialer := websocket.Dialer{HandshakeTimeout: sttHandshakeTimeout}
	dialStart := time.Now()
	conn, _, err := dialer.DialContext(ctx, worker.sttURL, headers)
	if err != nil {
		// A cancelled dial is a normal teardown, not an error worth logging.
		if ctx.Err() == nil {
			log.Printf("open STT WebSocket: %v", err)
		}
		// No reader goroutine exists on this path, so close the channel here to make
		// waitForTranscript fail fast. Once readSonioxSTTMessages starts, it owns closing
		// the channel so the two cannot close it twice.
		close(worker.transcriptChannel)
		return
	}
	log.Printf("STT WebSocket connected in %v", time.Since(dialStart).Round(time.Millisecond))
	defer conn.Close()

	// A cancel that raced with the dial means no reader will ever be started; close the
	// channel so waitForTranscript fails fast instead of waiting out its timeout.
	if ctx.Err() != nil {
		close(worker.transcriptChannel)
		return
	}
	go readSonioxSTTMessages(conn, worker.transcriptChannel)

	// Soniox needs a JSON start message before any audio, and the worker owns the write
	// order, so it is sent here rather than from the request handler.
	if !sendSonioxConfig(conn) {
		return
	}

	for {
		select {
		case <-ctx.Done():
			return
		case item := <-worker.audioChannel:
			if !sendSTTChunk(conn, item.audioData, item.commit) {
				// Returning closes the socket, which makes readSonioxSTTMessages return and
				// close the transcript channel, so the run fails fast rather than timing out.
				return
			}
		}
	}
}

// enqueue queues audio or a commit without ever blocking the caller. The queue holds a
// whole capture window, so only a worker that has stopped consuming can make this drop.
func (worker *sttWorker) enqueue(item sttAudioItem) {
	select {
	case worker.audioChannel <- item:
	default:
		log.Printf("STT worker queue full, discarding chunk (commit=%t)", item.commit)
	}
}

// stop cancels the worker. A cancel during the handshake can take up to
// sttHandshakeTimeout to unwind because gorilla's DialContext does not interrupt a
// blocked handshake read; run closes the connection once the dial returns. Accepting
// that delay keeps the worker free of a raw-socket hook for a path that only happens on
// cancellation.
func (worker *sttWorker) stop() {
	worker.cancel()
}

// closeSTTWorker stops the run's STT worker and closes its socket. If the worker is
// still dialing, the cancelled context aborts the dial. It is safe to call when no
// worker was started (recording mode, empty API key) or more than once.
func closeSTTWorker(pipeline *pipelineState) {
	if pipeline.sttWorker != nil {
		pipeline.sttWorker.stop()
		pipeline.sttWorker = nil
	}
}

// readSonioxSTTMessages reads Soniox realtime STT responses and accumulates final token
// text until the server emits the <fin> marker that acknowledges a finalize request.
// Non-final tokens are provisional and are deliberately dropped: the final version of
// each token is sent exactly once, so only final tokens can be concatenated safely. If the
// connection drops before a transcript arrives, the channel is closed so waitForTranscript
// can fail fast instead of waiting for the full timeout.
func readSonioxSTTMessages(conn *websocket.Conn, transcriptChannel chan string) {
	var finalText strings.Builder
	for {
		_, messageBytes, err := conn.ReadMessage()
		if err != nil {
			log.Printf("Soniox STT WebSocket read: %v", err)
			close(transcriptChannel)
			return
		}

		var message struct {
			Tokens []struct {
				Text    string `json:"text"`
				IsFinal bool   `json:"is_final"`
			} `json:"tokens"`
			ErrorCode    int    `json:"error_code"`
			ErrorMessage string `json:"error_message"`
		}
		if err := json.Unmarshal(messageBytes, &message); err != nil {
			log.Printf("Soniox STT WebSocket: unmarshal message: %v", err)
			continue
		}

		if message.ErrorCode != 0 || message.ErrorMessage != "" {
			// The server closes the connection right after an error frame, so the read
			// loop will exit on its own; logging is all that is needed here.
			log.Printf("Soniox STT WebSocket: error from server: code=%d message=%q", message.ErrorCode, message.ErrorMessage)
		}

		for _, token := range message.Tokens {
			if !token.IsFinal {
				continue
			}
			switch token.Text {
			case "<fin>":
				// Publish and stop consuming immediately: the frame may carry tokens after
				// the marker (Soniox does not promise it is last), and those are not part
				// of the finalized utterance.
				text := strings.TrimSpace(finalText.String())
				select {
				case transcriptChannel <- text:
				default:
					log.Printf("Soniox STT WebSocket: transcriptChannel full, discarding duplicate transcript")
				}
				return
			case "<end>":
				// Endpoint detection is not enabled, but the marker is harmless if it
				// ever appears, so it is dropped rather than spoken.
			default:
				finalText.WriteString(token.Text)
			}
		}
	}
}

// inferVADWithContext scores one 512-sample VAD window with the 64 samples of context
// that Silero v5 expects in front of it, and stores the tail of that window as the
// context for the next call.
//
// The library's Infer() prepends its own stored context only while currSample > 0, and
// only Detect() advances currSample, so calling Infer() directly hands the model a bare
// window. We build the context ourselves rather than call Detect() because Detect()
// consumes a whole buffer and returns speech segments, while the pipeline needs one
// probability per streamed window so it can apply its own start and continue thresholds
// frame by frame. This relies on Infer() passing its argument to the model unchanged: if
// a later library version prepends the context inside Infer(), the model would receive
// 640 samples and these scores would mean nothing, so check that before any upgrade.
func inferVADWithContext(pipeline *pipelineState, connection *connectionState, samples []float32) (float32, error) {
	// The stored context has no spare capacity, so append copies into a fresh slice
	// instead of writing samples into the context we are about to send.
	modelInput := append(pipeline.vadContext[:], samples...)
	ortMutex.Lock()
	probability, err := connection.detector.Infer(modelInput)
	ortMutex.Unlock()

	// Advance the context even when inference fails, otherwise the next window would be
	// scored against audio two windows old.
	copy(pipeline.vadContext[:], samples[len(samples)-vadContextSampleCount:])
	return probability, err
}

// handleVoiceAssistantAudio handles message type 106. It accumulates PCM chunks into
// pipeline.audioBuffer while the pipeline is active. Each incoming chunk is fed through
// the Silero VAD in 1024-byte (32ms, 512-sample) windows to detect end-of-speech. The
// pipeline is finalized when 1280ms of consecutive silence follows detected speech, or
// when the hard audioCaptureWindow maximum is reached. Audio frames arriving when the
// pipeline is inactive are silently ignored.
func handleVoiceAssistantAudio(writer io.Writer, data []byte, pipeline *pipelineState, connection *connectionState, ttsURL string, errorURL string, ttsResponseURL string) error {
	if !pipeline.active {
		log.Printf("audio chunk received but no active pipeline, ignoring")
		return nil
	}

	if pipeline.live != nil {
		var chunk api.VoiceAssistantAudio
		if err := proto.Unmarshal(data, &chunk); err != nil {
			log.Printf("unmarshal VoiceAssistantAudio: %v", err)
			return nil
		}
		// Prefer the second microphone channel when the firmware provides it; it is the
		// unprocessed tap, while data is passed through AGC.
		pcm := chunk.GetData2()
		usedData2 := len(pcm) > 0
		if !usedData2 {
			pcm = chunk.GetData()
		}
		if len(pcm) == 0 {
			return nil
		}
		if !pipeline.vadStartSent {
			pipeline.vadStartSent = true
			pipeline.firstAudioTime = time.Now()
			log.Printf("Gemini Live first audio chunk for device %q: %d bytes (data2=%t)",
				connection.deviceName, len(pcm), usedData2)
		}
		if err := pipeline.live.session.sendAudio(pcm); err != nil && err != errLiveSessionClosed {
			log.Printf("Gemini Live send audio for device %q: %v", connection.deviceName, err)
		}
		return nil
	}

	if recordDir != "" {
		return handleRecordingAudio(writer, data, pipeline, connection)
	}

	var chunk api.VoiceAssistantAudio
	if err := proto.Unmarshal(data, &chunk); err != nil {
		log.Printf("unmarshal VoiceAssistantAudio: %v", err)
		return nil
	}

	if !pipeline.vadStartSent {
		log.Printf("first audio chunk received, sending STT_VAD_START")
		if err := sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_STT_VAD_START, nil); err != nil {
			return err
		}
		pipeline.vadStartSent = true
		pipeline.firstAudioTime = time.Now()
	}

	chunkData := chunk.GetData()
	pipeline.audioBuffer = append(pipeline.audioBuffer, chunkData...)

	// Hand the chunk to the STT worker rather than writing it here: the worker may still
	// be dialing, and this handler must stay fast enough to process every 32ms frame.
	if pipeline.sttWorker != nil {
		pipeline.sttWorker.enqueue(sttAudioItem{audioData: chunkData})
	}

	// Prepend any leftover bytes from the previous chunk, then process complete VAD windows.
	// Each window is vadFrameSize bytes (512 samples at 16kHz, 16-bit LE = 32ms of audio).
	// The pipeline needs one probability per fixed-size window to apply its thresholds, so
	// windows are fed to the detector one at a time rather than as one whole buffer.
	pipeline.vadFrameBuffer = append(pipeline.vadFrameBuffer, chunkData...)
	for len(pipeline.vadFrameBuffer) >= vadFrameSize {
		frame := pipeline.vadFrameBuffer[:vadFrameSize]
		pipeline.vadFrameBuffer = pipeline.vadFrameBuffer[vadFrameSize:]

		// Convert 16-bit signed LE PCM bytes to float32 samples normalised to [-1, 1].
		samples := make([]float32, vadFrameSize/2)
		for i := range samples {
			sample := int16(binary.LittleEndian.Uint16(frame[i*2 : i*2+2]))
			samples[i] = float32(sample) / 32768.0
		}

		probability, err := inferVADWithContext(pipeline, connection, samples)
		if err != nil {
			log.Printf("VAD infer error: %v", err)
			continue
		}

		if probability > pipeline.peakSpeechProbability {
			pipeline.peakSpeechProbability = probability
		}

		if !pipeline.speechDetected {
			if probability >= speechStartThreshold {
				pipeline.consecutiveSpeechFrames++
				if pipeline.consecutiveSpeechFrames >= speechStartFramesRequired {
					pipeline.speechDetected = true
					pipeline.consecutiveSilenceFrames = 0
					pipeline.peakSilenceRunProbability = 0
					log.Printf("speech start detected after %d consecutive frames", pipeline.consecutiveSpeechFrames)
				}
			} else {
				pipeline.consecutiveSpeechFrames = 0
			}
			continue
		}

		if probability >= speechContinueThreshold {
			pipeline.consecutiveSilenceFrames = 0
			pipeline.peakSilenceRunProbability = 0
		} else {
			pipeline.consecutiveSilenceFrames++
			if probability > pipeline.peakSilenceRunProbability {
				pipeline.peakSilenceRunProbability = probability
			}
			if pipeline.consecutiveSilenceFrames >= silenceFramesRequired {
				log.Printf("VAD end-of-speech detected after %d silence frames, finalising pipeline "+
					"(peak speech probability %.3f, peak silence run probability %.3f)",
					pipeline.consecutiveSilenceFrames, pipeline.peakSpeechProbability,
					pipeline.peakSilenceRunProbability)
				pipeline.active = false
				// Commit the transcript: queue a commit after all audio queued so far so
				// Soniox finalizes transcription with the complete utterance.
				if pipeline.sttWorker != nil {
					pipeline.sttWorker.enqueue(sttAudioItem{commit: true})
				}
				return runPipelineResponse(writer, pipeline, connection, ttsURL, errorURL, ttsResponseURL)
			}
		}
	}

	elapsed := time.Since(pipeline.startTime)

	if !pipeline.speechDetected && time.Since(pipeline.firstAudioTime) >= preSpeechTimeout {
		log.Printf("no speech detected in %v after first audio, aborting pipeline "+
			"(peak probability %.3f, start threshold %.3f, request-to-first-audio delay %v)",
			preSpeechTimeout, pipeline.peakSpeechProbability, speechStartThreshold,
			pipeline.firstAudioTime.Sub(pipeline.startTime))
		pipeline.active = false
		// No transcript will ever arrive, so stop the worker now rather than leaving its
		// socket and goroutines running until the device disconnects.
		closeSTTWorker(pipeline)
		// No error event is sent here: hearing nothing after the wake word is the
		// normal outcome of an accidental trigger, and the error sound and error event
		// would make the device announce a failure. RUN_END alone returns it to idle.
		return sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_END, nil)
	}

	if elapsed >= audioCaptureWindow {
		// Hard safety cap: finalize even if VAD never triggered end-of-speech. The peak
		// silence run probability is logged with the frame count because the peak means
		// nothing when the count is zero: no silence run was in progress at the cap, either
		// because the last frame scored as speech or because speech never started.
		log.Printf("audio capture window elapsed, finalising pipeline "+
			"(peak speech probability %.3f, peak silence run probability %.3f, silence frames %d)",
			pipeline.peakSpeechProbability, pipeline.peakSilenceRunProbability,
			pipeline.consecutiveSilenceFrames)
		pipeline.active = false
		// Commit the transcript even on the hard cap so Soniox finalizes what it has.
		if pipeline.sttWorker != nil {
			pipeline.sttWorker.enqueue(sttAudioItem{commit: true})
		}
		return runPipelineResponse(writer, pipeline, connection, ttsURL, errorURL, ttsResponseURL)
	}

	return nil
}

// interUtteranceSilenceTimeout is how long to wait between utterances in recording mode
// before ending the session. This replaces the normal preSpeechTimeout for the
// inter-utterance gap, and is longer to give the speaker time to pause between words.
const interUtteranceSilenceTimeout = 5 * time.Second

// handleRecordingAudio handles audio chunks in recording mode. It buffers all audio for
// the entire session and writes one WAV file when the session ends. VAD is used only to
// track when speech last ended, for the inter-utterance silence timeout. The session ends
// after 5 seconds of silence since the last end-of-speech (or since session start if no
// speech has been detected yet).
func handleRecordingAudio(writer io.Writer, data []byte, pipeline *pipelineState, connection *connectionState) error {
	var chunk api.VoiceAssistantAudio
	if err := proto.Unmarshal(data, &chunk); err != nil {
		log.Printf("unmarshal VoiceAssistantAudio: %v", err)
		return nil
	}

	if !pipeline.vadStartSent {
		log.Printf("first audio chunk received in recording mode, sending STT_VAD_START")
		if err := sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_STT_VAD_START, nil); err != nil {
			return err
		}
		pipeline.vadStartSent = true
	}

	chunkData := chunk.GetData()
	pipeline.audioBuffer = append(pipeline.audioBuffer, chunkData...)
	// Same VAD frame processing as the normal pipeline: cut the audio into 1024-byte
	// (512-sample) windows, score each one through inferVADWithContext, which adds the
	// context the model needs, and track consecutive speech/silence frames.
	pipeline.vadFrameBuffer = append(pipeline.vadFrameBuffer, chunkData...)
	for len(pipeline.vadFrameBuffer) >= vadFrameSize {
		frame := pipeline.vadFrameBuffer[:vadFrameSize]
		pipeline.vadFrameBuffer = pipeline.vadFrameBuffer[vadFrameSize:]

		samples := make([]float32, vadFrameSize/2)
		for i := range samples {
			sample := int16(binary.LittleEndian.Uint16(frame[i*2 : i*2+2]))
			samples[i] = float32(sample) / 32768.0
		}

		probability, err := inferVADWithContext(pipeline, connection, samples)
		if err != nil {
			log.Printf("VAD infer error: %v", err)
			continue
		}

		if !pipeline.speechDetected {
			if probability >= speechStartThreshold {
				pipeline.consecutiveSpeechFrames++
				if pipeline.consecutiveSpeechFrames >= speechStartFramesRequired {
					pipeline.speechDetected = true
					pipeline.consecutiveSilenceFrames = 0
					log.Printf("speech start detected after %d consecutive frames", pipeline.consecutiveSpeechFrames)
				}
			} else {
				pipeline.consecutiveSpeechFrames = 0
			}
			continue
		}

		if probability >= speechContinueThreshold {
			pipeline.consecutiveSilenceFrames = 0
		} else {
			pipeline.consecutiveSilenceFrames++
			if pipeline.consecutiveSilenceFrames >= silenceFramesRequired {
				log.Printf("VAD end-of-speech detected after %d silence frames", pipeline.consecutiveSilenceFrames)
				// Record when speech ended so the silence timeout is measured from here.
				// audioBuffer and vadFrameBuffer are intentionally kept intact — the whole
				// session is saved as one WAV at the end, not per utterance.
				pipeline.lastSpeechEndTime = time.Now()
				pipeline.speechDetected = false
				pipeline.consecutiveSpeechFrames = 0
				pipeline.consecutiveSilenceFrames = 0
			}
		}
	}

	// Check the inter-utterance silence timeout. We only apply this when no speech has
	// been detected since the last end-of-speech (i.e. we are in a silence gap).
	// Once speech starts again, we wait for the next end-of-speech via the VAD loop above.
	if !pipeline.speechDetected {
		// Use lastSpeechEndTime if speech has ended at least once; otherwise use
		// startTime so a session with no speech at all also times out.
		referenceTime := pipeline.lastSpeechEndTime
		if referenceTime.IsZero() {
			referenceTime = pipeline.startTime
		}
		if time.Since(referenceTime) >= interUtteranceSilenceTimeout {
			log.Printf("inter-utterance silence timeout after %v, ending session", interUtteranceSilenceTimeout)
			// Only write a file if we actually captured speech. A session that times
			// out with pure silence (e.g. accidental trigger) produces no WAV.
			if !pipeline.lastSpeechEndTime.IsZero() {
				filePath, err := nextRecordingPath(buildWAV(pipeline.audioBuffer))
				if err != nil {
					log.Printf("write WAV file: %v", err)
				} else {
					log.Printf("saved session recording to %s", filePath)
				}
			}
			pipeline.active = false
			// The device needs a brief pause before RUN_END, otherwise it stays
			// in the "processing" state (blinking white). Without this delay the
			// event arrives before the device has finished processing the last
			// audio frames internally.
			time.Sleep(50 * time.Millisecond)
			return sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_END, nil)
		}
	}

	return nil
}

// nextRecordingPath writes one session recording to the next numbered file in recordDir
// and returns its path. The counter is only advanced once the file exists, so a failed
// write leaves its number free for the next session instead of leaving a gap.
func nextRecordingPath(wav []byte) (string, error) {
	recordingFileCounterMutex.Lock()
	defer recordingFileCounterMutex.Unlock()

	filePath := filepath.Join(recordDir, fmt.Sprintf("%03d.wav", recordingFileCounter+1))
	if err := os.WriteFile(filePath, wav, 0o644); err != nil {
		return "", fmt.Errorf("write WAV file %s: %w", filePath, err)
	}
	recordingFileCounter++
	return filePath, nil
}

// buildWAV wraps raw 16-bit signed LE PCM data (16kHz, mono) in a standard RIFF/WAVE
// header and returns the complete WAV file as a byte slice. The header constants match
// the audio format produced by the ESPHome voice assistant pipeline.
func buildWAV(pcmData []byte) []byte {
	const (
		sampleRate    = 16000
		channels      = 1
		bitsPerSample = 16
		audioFormat   = 1 // PCM
	)
	dataSize := uint32(len(pcmData))
	byteRate := uint32(sampleRate * channels * bitsPerSample / 8)
	blockAlign := uint16(channels * bitsPerSample / 8)

	// RIFF/WAVE header: 44 bytes total. The four-character chunk IDs ("RIFF", "WAVE",
	// "fmt ", "data") are written as raw bytes rather than via binary.Write so that
	// binary.BigEndian is not needed just for ASCII literals.
	header := struct {
		ChunkID       [4]byte
		ChunkSize     uint32
		Format        [4]byte
		Subchunk1ID   [4]byte
		Subchunk1Size uint32
		AudioFormat   uint16
		NumChannels   uint16
		SampleRate    uint32
		ByteRate      uint32
		BlockAlign    uint16
		BitsPerSample uint16
		Subchunk2ID   [4]byte
		Subchunk2Size uint32
	}{
		ChunkID:       [4]byte{'R', 'I', 'F', 'F'},
		ChunkSize:     36 + dataSize, // 36 = header size minus the 8 bytes for ChunkID and ChunkSize
		Format:        [4]byte{'W', 'A', 'V', 'E'},
		Subchunk1ID:   [4]byte{'f', 'm', 't', ' '},
		Subchunk1Size: 16,
		AudioFormat:   audioFormat,
		NumChannels:   channels,
		SampleRate:    sampleRate,
		ByteRate:      byteRate,
		BlockAlign:    blockAlign,
		BitsPerSample: bitsPerSample,
		Subchunk2ID:   [4]byte{'d', 'a', 't', 'a'},
		Subchunk2Size: dataSize,
	}

	var wavBuffer bytes.Buffer
	// binary.Write errors only when the destination writer fails or the value is not
	// a fixed-size type. Both conditions are impossible here, so we ignore the error.
	_ = binary.Write(&wavBuffer, binary.LittleEndian, header)
	_, _ = wavBuffer.Write(pcmData)
	return wavBuffer.Bytes()
}

// sttWriteTimeout bounds a single STT WebSocket write so a stalled
// connection cannot block the worker indefinitely.
const sttWriteTimeout = 5 * time.Second

// sonioxContextGeneralItem is one key-value fact in the Soniox context general section.
type sonioxContextGeneralItem struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// sonioxContext is the structured context sent to Soniox to improve recognition of the
// home's device names and commands.
type sonioxContext struct {
	General []sonioxContextGeneralItem `json:"general"`
	Text    string                     `json:"text"`
	Terms   []string                   `json:"terms"`
}

// sonioxHomeContext steers transcription of home voice commands. It is derived from
// the loaded catalogue so it only mentions controls that are actually available. The
// last sentence of Text is needed because some devices are configured with a general
// assistant backend, so the context must not push general questions toward home
// commands.
func sonioxHomeContext() sonioxContext {
	context := sonioxContext{
		General: []sonioxContextGeneralItem{
			{Key: "domain", Value: "home automation voice assistant"},
		},
	}
	if homeCatalogue == nil {
		context.Text = "Changing the speaker volume. The speaker sometimes asks general questions too."
		return context
	}

	terms := []string{}
	rooms := []string{}
	if command, ok := homeCatalogue.command(formRoomLightPower); ok {
		rooms = append(rooms, command.Values.Room...)
	}
	if len(rooms) > 0 {
		context.General = append(context.General, sonioxContextGeneralItem{
			Key: "rooms", Value: strings.Join(rooms, ", "),
		})
	}
	if _, ok := homeCatalogue.command(formLivingRoomCeilingPower); ok {
		terms = appendUnique(terms, "living room ceiling")
	}

	capabilities := []string{}
	hasLights := false
	for _, form := range []string{
		formRoomLightPower, formRoomLightBrightness, formRoomLightColor,
		formLivingRoomCeilingPower, formLivingRoomCeilingBrightness, formLivingRoomCeilingColor,
		formAllLightsPower,
	} {
		if _, ok := homeCatalogue.command(form); ok {
			hasLights = true
			break
		}
	}
	if hasLights {
		capabilities = append(capabilities, "controlling lights")
		terms = appendUnique(terms, "brightness", "color")
	}
	deviceActions := homeDeviceActions(homeCatalogue)
	if len(deviceActions) > 0 {
		capabilities = append(capabilities, "controlling home devices")
		for _, form := range []string{formChristmasTreePower, formTVPower, formPrinterPower, formVacuumAction} {
			if _, ok := homeCatalogue.command(form); ok {
				terms = appendUnique(terms, strings.Join(strings.Fields(form)[:len(strings.Fields(form))-1], " "))
			}
		}
	}
	if _, ok := homeCatalogue.command(formGlobalAutomation); ok {
		capabilities = append(capabilities, "turning home automation on or off")
		terms = appendUnique(terms, "automation")
	} else if _, ok := homeCatalogue.command(formRoomAutomation); ok {
		capabilities = append(capabilities, "turning room automation on or off")
		terms = appendUnique(terms, "automation")
	}
	if _, ok := homeCatalogue.command(formComputerWake); ok {
		capabilities = append(capabilities, "waking the computer")
	}
	capabilities = append(capabilities, "opening the building door", "changing the speaker volume")
	terms = appendUnique(terms, "building door")

	context.Text = "Short spoken commands to a home voice assistant: " +
		strings.Join(capabilities, ", ") + ". The speaker sometimes asks general questions too."
	context.Terms = terms
	return context
}

type chatToolDefinition struct {
	Type     string           `json:"type"`
	Function chatToolFunction `json:"function"`
}

type chatToolFunction struct {
	Name        string             `json:"name"`
	Description string             `json:"description"`
	Parameters  chatToolParameters `json:"parameters"`
}

type chatToolParameters struct {
	Type       string                      `json:"type"`
	Properties map[string]chatToolProperty `json:"properties"`
	Required   []string                    `json:"required,omitempty"`
}

type chatToolProperty struct {
	Type        string   `json:"type"`
	Description string   `json:"description,omitempty"`
	Enum        []string `json:"enum,omitempty"`
	Minimum     *int     `json:"minimum,omitempty"`
	Maximum     *int     `json:"maximum,omitempty"`
}

// homeToolDefinitions derives the home tools from the loaded catalogue. A disabled
// catalogue produces no home tools at all, including the building door exception.
func homeToolDefinitions() []chatToolDefinition {
	if homeCatalogue == nil {
		return nil
	}
	var definitions []chatToolDefinition
	if definition, ok := homeLightPowerToolDefinition(homeCatalogue); ok {
		definitions = append(definitions, definition)
	}
	if definition, ok := homeLightBrightnessToolDefinition(homeCatalogue); ok {
		definitions = append(definitions, definition)
	}
	if definition, ok := homeLightColorToolDefinition(homeCatalogue); ok {
		definitions = append(definitions, definition)
	}
	if definition, ok := homeDeviceToolDefinition(homeCatalogue); ok {
		definitions = append(definitions, definition)
	}
	if definition, ok := homeAutomationToolDefinition(homeCatalogue); ok {
		definitions = append(definitions, definition)
	}
	if _, ok := homeCatalogue.command(formComputerWake); ok {
		definitions = append(definitions, homeNoArgumentToolDefinition("wake_computer", "Wake the computer."))
	}
	definitions = append(definitions, homeNoArgumentToolDefinition("open_building_door", "Open the building door."))
	return definitions
}

func homeLightPowerToolDefinition(catalogue *commandCatalogue) (chatToolDefinition, bool) {
	rooms := []string{}
	states := []string{}
	if command, ok := catalogue.command(formRoomLightPower); ok {
		rooms = appendUnique(rooms, command.Values.Room...)
		states = appendUnique(states, command.Actions...)
	}
	if command, ok := catalogue.command(formAllLightsPower); ok {
		rooms = appendUnique(rooms, "all")
		states = appendUnique(states, command.Actions...)
	}
	if command, ok := catalogue.command(formLivingRoomCeilingPower); ok {
		rooms = appendUnique(rooms, "living room ceiling")
		states = appendUnique(states, command.Actions...)
	}
	if len(rooms) == 0 || len(states) == 0 {
		return chatToolDefinition{}, false
	}
	return chatToolDefinition{
		Type: "function",
		Function: chatToolFunction{
			Name:        "set_lights",
			Description: "Turn the lights in a room on or off, all lights at once, or the living room ceiling. Use living room for the small lamp and living room ceiling for the separate ceiling light.",
			Parameters: chatToolParameters{
				Type: "object",
				Properties: map[string]chatToolProperty{
					"room":  {Type: "string", Enum: rooms, Description: "The room, all for every room, or living room ceiling."},
					"state": {Type: "string", Enum: states, Description: "Whether to turn the lights on or off."},
				},
				Required: []string{"room", "state"},
			},
		},
	}, true
}

func homeLightBrightnessToolDefinition(catalogue *commandCatalogue) (chatToolDefinition, bool) {
	rooms := []string{}
	var brightness *catalogueBrightness
	if command, ok := catalogue.command(formRoomLightBrightness); ok {
		rooms = appendUnique(rooms, command.Values.Room...)
		brightness = command.Values.Brightness
	}
	if command, ok := catalogue.command(formLivingRoomCeilingBrightness); ok {
		rooms = appendUnique(rooms, "living room ceiling")
		if brightness == nil {
			brightness = command.Values.Brightness
		}
	}
	if len(rooms) == 0 || brightness == nil {
		return chatToolDefinition{}, false
	}
	return chatToolDefinition{
		Type: "function",
		Function: chatToolFunction{
			Name:        "set_light_brightness",
			Description: "Set the brightness of the lights in a room or the living room ceiling as a percentage.",
			Parameters: chatToolParameters{
				Type: "object",
				Properties: map[string]chatToolProperty{
					"room":    {Type: "string", Enum: rooms, Description: "The room or living room ceiling."},
					"percent": {Type: "integer", Description: "Brightness from 0 to 100.", Minimum: intPointer(brightness.Minimum), Maximum: intPointer(brightness.Maximum)},
				},
				Required: []string{"room", "percent"},
			},
		},
	}, true
}

func homeLightColorToolDefinition(catalogue *commandCatalogue) (chatToolDefinition, bool) {
	rooms := []string{}
	if command, ok := catalogue.command(formRoomLightColor); ok {
		rooms = appendUnique(rooms, command.Values.Room...)
	}
	if _, ok := catalogue.command(formLivingRoomCeilingColor); ok {
		rooms = appendUnique(rooms, "living room ceiling")
	}
	if len(rooms) == 0 {
		return chatToolDefinition{}, false
	}
	return chatToolDefinition{
		Type: "function",
		Function: chatToolFunction{
			Name:        "set_light_color",
			Description: "Set the colour of the lights in a room or the living room ceiling.",
			Parameters: chatToolParameters{
				Type: "object",
				Properties: map[string]chatToolProperty{
					"room":  {Type: "string", Enum: rooms, Description: "The room or living room ceiling."},
					"color": {Type: "string", Description: "Six hex digits, for example FF0000."},
				},
				Required: []string{"room", "color"},
			},
		},
	}, true
}

func homeDeviceActions(catalogue *commandCatalogue) []string {
	choices := []string{}
	for _, form := range []string{formChristmasTreePower, formTVPower, formPrinterPower, formVacuumAction} {
		command, ok := catalogue.command(form)
		if !ok {
			continue
		}
		fields := strings.Fields(command.Command)
		prefix := strings.Join(fields[:len(fields)-1], " ")
		for _, action := range command.Actions {
			choices = appendUnique(choices, prefix+" "+action)
		}
	}
	return choices
}

func homeDeviceToolDefinition(catalogue *commandCatalogue) (chatToolDefinition, bool) {
	choices := homeDeviceActions(catalogue)
	if len(choices) == 0 {
		return chatToolDefinition{}, false
	}
	return chatToolDefinition{
		Type: "function",
		Function: chatToolFunction{
			Name:        "set_device",
			Description: "Run one available device action, such as turning the TV or christmas tree on or off, turning the printer on, or starting or docking the vacuum.",
			Parameters: chatToolParameters{
				Type: "object",
				Properties: map[string]chatToolProperty{
					"action": {Type: "string", Enum: choices, Description: "The device action to perform."},
				},
				Required: []string{"action"},
			},
		},
	}, true
}

func homeAutomationToolDefinition(catalogue *commandCatalogue) (chatToolDefinition, bool) {
	rooms := []string{}
	states := []string{}
	if command, ok := catalogue.command(formRoomAutomation); ok {
		rooms = appendUnique(rooms, command.Values.Room...)
		states = appendUnique(states, command.Actions...)
	}
	if command, ok := catalogue.command(formGlobalAutomation); ok {
		rooms = appendUnique(rooms, "all")
		states = appendUnique(states, command.Actions...)
	}
	if len(rooms) == 0 || len(states) == 0 {
		return chatToolDefinition{}, false
	}
	return chatToolDefinition{
		Type: "function",
		Function: chatToolFunction{
			Name:        "set_automation",
			Description: "Turn home automation on or off in a room. Room all covers every room except the middle bathroom, which brain2 excludes on purpose.",
			Parameters: chatToolParameters{
				Type: "object",
				Properties: map[string]chatToolProperty{
					"room":  {Type: "string", Enum: rooms, Description: "The room, or all for every room except the middle bathroom."},
					"state": {Type: "string", Enum: states, Description: "Whether to turn automation on or off."},
				},
				Required: []string{"room", "state"},
			},
		},
	}, true
}

func homeNoArgumentToolDefinition(name string, description string) chatToolDefinition {
	return chatToolDefinition{
		Type: "function",
		Function: chatToolFunction{
			Name:        name,
			Description: description,
			Parameters: chatToolParameters{
				Type:       "object",
				Properties: map[string]chatToolProperty{},
			},
		},
	}
}

func appendUnique(values []string, additions ...string) []string {
	for _, addition := range additions {
		if !stringInSlice(addition, values) {
			values = append(values, addition)
		}
	}
	return values
}

// replyToolDefinition asks the model to end its turn with its spoken reply and state
// whether the device should keep listening for an answer without another wake word.
var replyToolDefinition = chatToolDefinition{
	Type: "function",
	Function: chatToolFunction{
		Name:        "reply",
		Description: "Speak the text to the user and end the turn. Set wait_for_answer to true when the reply asks the user something or expects an answer.",
		Parameters: chatToolParameters{
			Type: "object",
			Properties: map[string]chatToolProperty{
				"text":            {Type: "string", Description: "The text to speak to the user."},
				"wait_for_answer": {Type: "boolean", Description: "Whether to listen for the user's answer without the wake word."},
			},
			Required: []string{"text", "wait_for_answer"},
		},
	},
}

func intPointer(value int) *int {
	return &value
}

// shortcutToolDefinitions are the shortcut management tools offered to backends with
// tools enabled when -shortcuts is set. They only ever expose a shortcut's regex and
// home command, never its URL.
var shortcutToolDefinitions = []chatToolDefinition{
	{
		Type: "function",
		Function: chatToolFunction{
			Name:        "list_shortcuts",
			Description: "List every shortcut with its index, regex pattern, and either the home command or custom: true. Use the returned indexes with update_shortcut and delete_shortcut.",
			Parameters: chatToolParameters{
				Type:       "object",
				Properties: map[string]chatToolProperty{},
			},
		},
	},
	{
		Type: "function",
		Function: chatToolFunction{
			Name:        "create_shortcut",
			Description: "Create a shortcut that runs a home command when the whole transcript matches. The regex must start with ^ and end with $. Matching is case-insensitive, and transcripts often end with punctuation such as a full stop, so allow it (for example ^movie time\\W*$). The command may use regex capture placeholders ($1, ${1}, ${name}; $$ for a literal $) filled from the transcript at match time; use ${1} when text follows a placeholder directly. For example, regex ^office (\\d+) percent\\W*$ with command office lights brightness ${1} sends office lights brightness 5 for office 5 percent. A command without placeholders must be one the loaded home command catalogue supports (standard forms and allowed legacy equivalents) or building door open; a command with placeholders only needs every placeholder to refer to an existing group, and the expanded command is validated against the catalogue when the shortcut matches.",
			Parameters: chatToolParameters{
				Type: "object",
				Properties: map[string]chatToolProperty{
					"regex":   {Type: "string", Description: "Anchored regex starting with ^ and ending with $."},
					"command": {Type: "string", Description: "A catalogue-supported home command or allowed legacy equivalent, or a template using captures, for example kitchen light off or office lights brightness ${1}."},
				},
				Required: []string{"regex", "command"},
			},
		},
	},
	{
		Type: "function",
		Function: chatToolFunction{
			Name:        "update_shortcut",
			Description: "Replace an existing home shortcut. Use an index from list_shortcuts. The regex must start with ^ and end with $. Matching is case-insensitive, and transcripts often end with punctuation such as a full stop, so allow it (for example ^movie time\\W*$). The command may use regex capture placeholders ($1, ${1}, ${name}; $$ for a literal $) filled from the transcript at match time; use ${1} when text follows a placeholder directly. For example, regex ^office (\\d+) percent\\W*$ with command office lights brightness ${1} sends office lights brightness 5 for office 5 percent. A command without placeholders must be one the loaded home command catalogue supports (standard forms and allowed legacy equivalents) or building door open; a command with placeholders only needs every placeholder to refer to an existing group, and the expanded command is validated against the catalogue when the shortcut matches. Custom shortcuts cannot be updated.",
			Parameters: chatToolParameters{
				Type: "object",
				Properties: map[string]chatToolProperty{
					"index":   {Type: "integer", Description: "Shortcut index from list_shortcuts.", Minimum: intPointer(0)},
					"regex":   {Type: "string", Description: "Anchored regex starting with ^ and ending with $."},
					"command": {Type: "string", Description: "A catalogue-supported home command or allowed legacy equivalent, or a template using captures, for example kitchen light off or office lights brightness ${1}."},
				},
				Required: []string{"index", "regex", "command"},
			},
		},
	},
	{
		Type: "function",
		Function: chatToolFunction{
			Name:        "delete_shortcut",
			Description: "Delete an existing home shortcut by index from list_shortcuts. Custom shortcuts cannot be deleted.",
			Parameters: chatToolParameters{
				Type: "object",
				Properties: map[string]chatToolProperty{
					"index": {Type: "integer", Description: "Shortcut index from list_shortcuts.", Minimum: intPointer(0)},
				},
				Required: []string{"index"},
			},
		},
	},
}

// enabledToolDefinitions returns the tool definitions currently offered to backends
// with tools enabled. reply is always offered; shortcut tools are included only when
// -shortcuts is set.
func enabledToolDefinitions() []chatToolDefinition {
	homeTools := homeToolDefinitions()
	definitions := make([]chatToolDefinition, 0, len(homeTools)+1+len(shortcutToolDefinitions))
	definitions = append(definitions, homeTools...)
	definitions = append(definitions, replyToolDefinition)
	if shortcutsFilePath != "" {
		definitions = append(definitions, shortcutToolDefinitions...)
	}
	return definitions
}

// sendSonioxConfig sends the JSON start message that configures a Soniox transcription
// session. It must be the first message on the connection, before any audio. The stream
// uses manual finalization, so endpoint detection stays off and the pipeline decides when
// the utterance ends. Returns true on success, false on any error (which is logged).
func sendSonioxConfig(conn *websocket.Conn) bool {
	settingsMutex.RLock()
	language := currentSettings.SttLanguage
	settingsMutex.RUnlock()

	message := struct {
		Model         string        `json:"model"`
		AudioFormat   string        `json:"audio_format"`
		SampleRate    int           `json:"sample_rate"`
		NumChannels   int           `json:"num_channels"`
		LanguageHints []string      `json:"language_hints"`
		Context       sonioxContext `json:"context"`
	}{
		Model:         "stt-rt-v6",
		AudioFormat:   "pcm_s16le",
		SampleRate:    16000,
		NumChannels:   1,
		LanguageHints: []string{language},
		Context:       sonioxHomeContext(),
	}
	messageBytes, err := json.Marshal(message)
	if err != nil {
		log.Printf("sendSonioxConfig: marshal message: %v", err)
		return false
	}
	conn.SetWriteDeadline(time.Now().Add(sttWriteTimeout))
	if err := conn.WriteMessage(websocket.TextMessage, messageBytes); err != nil {
		log.Printf("sendSonioxConfig: write message: %v", err)
		return false
	}
	return true
}

// sendSTTChunk sends a single PCM audio chunk to the Soniox realtime STT WebSocket.
// Soniox takes raw binary frames and a separate finalize control message when commit is
// true. Returns true on success, false on any error (which is also logged). The STT worker
// stops sending on false because the run will fail when the read side closes.
func sendSTTChunk(conn *websocket.Conn, audioData []byte, commit bool) bool {
	conn.SetWriteDeadline(time.Now().Add(sttWriteTimeout))
	messageType := websocket.BinaryMessage
	payload := audioData
	if commit {
		messageType = websocket.TextMessage
		payload = []byte(`{"type":"finalize"}`)
	}
	if err := conn.WriteMessage(messageType, payload); err != nil {
		log.Printf("sendSTTChunk: write message: %v", err)
		return false
	}
	return true
}

// waitForTranscript waits up to sttTranscriptTimeout for the finalized transcript from the
// Soniox realtime STT WebSocket. Returns the transcript text, or an error if the timeout
// elapses, the channel is closed (connection dropped), or the pipeline has no transcript
// channel.
func waitForTranscript(pipeline *pipelineState) (string, error) {
	if pipeline.transcriptChannel == nil {
		return "", fmt.Errorf("no STT transcript channel (pipeline not initialized)")
	}
	select {
	case transcript, ok := <-pipeline.transcriptChannel:
		if !ok {
			// Channel was closed by readSonioxSTTMessages because the connection dropped
			// before a finalized transcript arrived.
			return "", fmt.Errorf("STT WebSocket connection closed before transcript arrived")
		}
		return transcript, nil
	case <-time.After(sttTranscriptTimeout):
		return "", fmt.Errorf("timed out waiting for STT transcript after %v", sttTranscriptTimeout)
	}
}

// maxChatModelCalls bounds how many model calls one request can make while following
// tool calls, so a model that keeps calling tools cannot loop indefinitely.
const maxChatModelCalls = 5

// chatReplyTimeout bounds all model calls and home tool sends for one spoken reply.
const chatReplyTimeout = 45 * time.Second

// conversationHistoryTimeout is how long a device's conversation history is kept after
// the last turn. Five minutes is long enough to cover a pause between wake words while
// letting a new conversation start clean without an explicit reset.
const conversationHistoryTimeout = 5 * time.Minute

// replyArguments extracts the spoken text and listen decision from a reply tool call.
// wait_for_answer decodes into a pointer so an omitted argument is detected instead of
// defaulting to false.
func replyArguments(toolCall chatToolCall) (string, bool, error) {
	var arguments struct {
		Text          string `json:"text"`
		WaitForAnswer *bool  `json:"wait_for_answer"`
	}
	if err := decodeToolArguments(toolCall.Function.Arguments, &arguments); err != nil {
		return "", false, err
	}
	if strings.TrimSpace(arguments.Text) == "" {
		return "", false, fmt.Errorf("text is required")
	}
	if arguments.WaitForAnswer == nil {
		return "", false, fmt.Errorf("wait_for_answer is required")
	}
	return arguments.Text, *arguments.WaitForAnswer, nil
}

// requestReply sends the device's conversation history plus transcript to its chat
// backend and returns the assistant's reply text, whether it asked to listen for a
// follow-up, and any error. When the backend has tools enabled and the assistant calls
// them, each call is carried out and its result sent back to the model until it produces
// a final text reply or a valid reply tool call. The whole turn, including tool calls
// and tool results, is added to the history only once the backend answers successfully.
func (connection *connectionState) requestReply(transcript string) (string, bool, error) {
	backend := connection.backend
	if backend == nil {
		return "", false, fmt.Errorf("no chat backend configured for device %q", connection.deviceName)
	}
	if backend.Live {
		return "", false, fmt.Errorf("chat backend %q is a Gemini Live backend and cannot handle text replies", backend.Name)
	}
	statusChatRequests.Add(1)

	if !connection.historyUpdatedAt.IsZero() && time.Since(connection.historyUpdatedAt) > conversationHistoryTimeout {
		connection.clearHistory()
	}

	ctx, cancel := context.WithTimeout(context.Background(), chatReplyTimeout)
	defer cancel()

	messages := make([]chatMessage, 0, len(connection.history)+2)
	if backend.SystemPrompt != "" {
		messages = append(messages, chatMessage{Role: "system", Content: backend.SystemPrompt})
	}
	messages = append(messages, connection.history...)
	messages = append(messages, chatMessage{Role: "user", Content: transcript})

	turnMessages := []chatMessage{{Role: "user", Content: transcript}}
	for callIndex := 1; callIndex <= maxChatModelCalls; callIndex++ {
		log.Printf("chat request: device=%q backend=%s model=%s call=%d",
			connection.deviceName, backend.Name, backend.Model, callIndex)
		assistantMessage, err := callChatCompletion(ctx, backend, messages)
		if err != nil {
			return "", false, err
		}
		if len(assistantMessage.ToolCalls) == 0 {
			reply := assistantMessage.Content
			log.Printf("chat response: device=%q backend=%s model=%s reply=%q",
				connection.deviceName, backend.Name, backend.Model, reply)
			// Reuse the received message so provider fields such as extra_content stay
			// in the history for the next turn.
			assistantMessage.Role = "assistant"
			assistantMessage.ToolCalls = nil
			turnMessages = append(turnMessages, assistantMessage)
			connection.appendHistory(turnMessages)
			return reply, false, nil
		}
		if !backend.Tools {
			return "", false, fmt.Errorf("chat backend %q returned tool calls while tools are disabled", backend.Name)
		}

		replyCallCount := 0
		for _, toolCall := range assistantMessage.ToolCalls {
			if toolCall.Function.Name == "reply" {
				replyCallCount++
			}
		}
		replyText := ""
		waitForAnswer := false
		replyFailure := ""
		switch {
		case replyCallCount > 1:
			replyFailure = "more than one reply call in one response"
		case replyCallCount == 1:
			for _, toolCall := range assistantMessage.ToolCalls {
				if toolCall.Function.Name != "reply" {
					continue
				}
				text, wait, err := replyArguments(toolCall)
				if err != nil {
					replyFailure = err.Error()
				} else {
					replyText = text
					waitForAnswer = wait
				}
				break
			}
		}
		replyValid := replyCallCount == 1 && replyFailure == ""

		// Do not execute tool calls from the last allowed model call unless they finish
		// the request via reply: the request has no room for another model call, so
		// otherwise it ends in an error sound and must not have side effects.
		if !replyValid && callIndex == maxChatModelCalls {
			break
		}

		assistantMessage.Role = "assistant"
		for index := range assistantMessage.ToolCalls {
			if assistantMessage.ToolCalls[index].Type == "" {
				assistantMessage.ToolCalls[index].Type = "function"
			}
		}
		messages = append(messages, assistantMessage)
		turnMessages = append(turnMessages, assistantMessage)
		for _, toolCall := range assistantMessage.ToolCalls {
			var toolResult string
			if toolCall.Function.Name == "reply" {
				if replyValid {
					toolResult = "replied"
				} else {
					toolResult = "failed: " + replyFailure
				}
			} else {
				toolResult = executeToolCall(ctx, toolCall)
			}
			toolMessage := chatMessage{
				Role:       "tool",
				ToolCallID: toolCall.ID,
				Content:    toolResult,
			}
			messages = append(messages, toolMessage)
			turnMessages = append(turnMessages, toolMessage)
		}
		if replyValid {
			log.Printf("chat response: device=%q backend=%s model=%s reply=%q wait_for_answer=%t",
				connection.deviceName, backend.Name, backend.Model, replyText, waitForAnswer)
			connection.appendHistory(turnMessages)
			return replyText, waitForAnswer, nil
		}
	}

	return "", false, fmt.Errorf("chat backend %q exceeded %d model calls without a final reply", backend.Name, maxChatModelCalls)
}

// callChatCompletion makes one non-streaming chat completion request and returns the
// assistant message, including any tool calls.
func callChatCompletion(ctx context.Context, backend *chatBackend, messages []chatMessage) (chatMessage, error) {
	// tool_choice is deliberately not sent. Forcing a tool call with "required" made
	// Anthropic models with extended thinking reject every request with a 400, as they
	// only accept "auto" or "none". A model that answers in plain text instead of
	// calling reply is spoken and ends the conversation.
	payload := struct {
		Model    string               `json:"model"`
		Messages []chatMessage        `json:"messages"`
		Tools    []chatToolDefinition `json:"tools,omitempty"`
	}{
		Model:    backend.Model,
		Messages: messages,
	}
	if backend.Tools {
		payload.Tools = enabledToolDefinitions()
	}
	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return chatMessage{}, fmt.Errorf("marshal chat request: %w", err)
	}

	endpoint := backend.BaseURL + "/chat/completions"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payloadBytes))
	if err != nil {
		return chatMessage{}, fmt.Errorf("create chat request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+backend.APIKey)

	response, err := chatClient.Do(request)
	if err != nil {
		return chatMessage{}, fmt.Errorf("chat request to backend %q: %w", backend.Name, err)
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 4*1024))
		return chatMessage{}, fmt.Errorf("chat backend %q returned status %d: %s", backend.Name, response.StatusCode, strings.TrimSpace(string(body)))
	}

	body, err := io.ReadAll(response.Body)
	if err != nil {
		return chatMessage{}, fmt.Errorf("read chat response from backend %q: %w", backend.Name, err)
	}
	var result struct {
		Choices []struct {
			Message chatMessage `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return chatMessage{}, fmt.Errorf("parse chat response from backend %q: %w", backend.Name, err)
	}
	if len(result.Choices) == 0 {
		return chatMessage{}, fmt.Errorf("chat backend %q returned no choices", backend.Name)
	}
	return result.Choices[0].Message, nil
}

// executeToolCall dispatches a tool call to the shortcut tools or the home tools.
func executeToolCall(ctx context.Context, toolCall chatToolCall) string {
	switch toolCall.Function.Name {
	case "list_shortcuts", "create_shortcut", "update_shortcut", "delete_shortcut":
		return executeShortcutToolCall(toolCall)
	default:
		return executeHomeToolCall(ctx, toolCall)
	}
}

// executeHomeToolCall validates one tool call and carries it out, returning the text sent
// back to the model. Invalid arguments and failed sends become a failed tool result
// rather than a Go error, so the model can correct itself and try again.
func executeHomeToolCall(ctx context.Context, toolCall chatToolCall) string {
	statusToolCalls.Add(1)
	command, err := homeToolCommand(toolCall.Function.Name, toolCall.Function.Arguments)
	if err != nil {
		log.Printf("home tool %s rejected: %v", toolCall.Function.Name, err)
		return "failed: " + err.Error()
	}
	log.Printf("home command %q (tool %s)", command, toolCall.Function.Name)
	if err := sendHomeCommand(ctx, command); err != nil {
		log.Printf("home command %q failed: %v", command, err)
		return "failed: " + err.Error()
	}
	return fmt.Sprintf("command sent: %s (this only means the command was sent, not that it is done)", command)
}

// homeToolCommand maps a tool call's name and JSON arguments to the exact brain2 gweet
// command string. Invalid arguments are reported as errors so the tool result tells the
// model what to fix.
func homeToolCommand(name string, arguments string) (string, error) {
	if homeCatalogue == nil {
		return "", fmt.Errorf("home commands are unavailable")
	}
	switch name {
	case "set_lights":
		var argumentsValue struct {
			Room  string `json:"room"`
			State string `json:"state"`
		}
		if err := decodeToolArguments(arguments, &argumentsValue); err != nil {
			return "", err
		}
		switch argumentsValue.Room {
		case "all":
			if err := validateCatalogueFormAction(formAllLightsPower, argumentsValue.State); err != nil {
				return "", err
			}
			return "all lights " + argumentsValue.State, nil
		case "living room ceiling":
			if err := validateCatalogueFormAction(formLivingRoomCeilingPower, argumentsValue.State); err != nil {
				return "", err
			}
			return "living room ceiling " + argumentsValue.State, nil
		default:
			if err := validateCatalogueRoomAction(formRoomLightPower, argumentsValue.Room, argumentsValue.State); err != nil {
				return "", err
			}
			return fmt.Sprintf("%s light %s", argumentsValue.Room, argumentsValue.State), nil
		}

	case "set_light_brightness":
		var argumentsValue struct {
			Room    string `json:"room"`
			Percent *int   `json:"percent"`
		}
		if err := decodeToolArguments(arguments, &argumentsValue); err != nil {
			return "", err
		}
		if argumentsValue.Percent == nil {
			return "", fmt.Errorf("invalid arguments: percent is required")
		}
		if argumentsValue.Room == "living room ceiling" {
			if err := validateCatalogueBrightness(formLivingRoomCeilingBrightness, "", *argumentsValue.Percent); err != nil {
				return "", err
			}
			return fmt.Sprintf("living room ceiling brightness %d", *argumentsValue.Percent), nil
		}
		if err := validateCatalogueBrightness(formRoomLightBrightness, argumentsValue.Room, *argumentsValue.Percent); err != nil {
			return "", err
		}
		return fmt.Sprintf("%s light brightness %d", argumentsValue.Room, *argumentsValue.Percent), nil

	case "set_light_color":
		var argumentsValue struct {
			Room  string `json:"room"`
			Color string `json:"color"`
		}
		if err := decodeToolArguments(arguments, &argumentsValue); err != nil {
			return "", err
		}
		if !isHexColor(argumentsValue.Color) {
			return "", fmt.Errorf("invalid color %q (must be six hex digits)", argumentsValue.Color)
		}
		if argumentsValue.Room == "living room ceiling" {
			if err := validateCatalogueColor(formLivingRoomCeilingColor, ""); err != nil {
				return "", err
			}
			return "living room ceiling color " + argumentsValue.Color, nil
		}
		if err := validateCatalogueColor(formRoomLightColor, argumentsValue.Room); err != nil {
			return "", err
		}
		return fmt.Sprintf("%s light color %s", argumentsValue.Room, argumentsValue.Color), nil

	case "set_device":
		var argumentsValue struct {
			Action string `json:"action"`
		}
		if err := decodeToolArguments(arguments, &argumentsValue); err != nil {
			return "", err
		}
		if err := validateEnum("action", argumentsValue.Action, homeDeviceActions(homeCatalogue)); err != nil {
			return "", err
		}
		return argumentsValue.Action, nil

	case "set_automation":
		var argumentsValue struct {
			Room  string `json:"room"`
			State string `json:"state"`
		}
		if err := decodeToolArguments(arguments, &argumentsValue); err != nil {
			return "", err
		}
		if argumentsValue.Room == "all" {
			if err := validateCatalogueFormAction(formGlobalAutomation, argumentsValue.State); err != nil {
				return "", err
			}
			return "automation " + argumentsValue.State, nil
		}
		if err := validateCatalogueRoomAction(formRoomAutomation, argumentsValue.Room, argumentsValue.State); err != nil {
			return "", err
		}
		return fmt.Sprintf("%s automation %s", argumentsValue.Room, argumentsValue.State), nil

	case "wake_computer":
		if err := validateCatalogueFormAction(formComputerWake, "wake"); err != nil {
			return "", err
		}
		if err := decodeNoArguments(arguments); err != nil {
			return "", err
		}
		return "computer wake", nil

	case "open_building_door":
		if err := decodeNoArguments(arguments); err != nil {
			return "", err
		}
		return "building door open", nil

	default:
		return "", fmt.Errorf("unknown tool %q", name)
	}
}

func validateCatalogueFormAction(form string, action string) error {
	command, ok := homeCatalogue.command(form)
	if !ok {
		return fmt.Errorf("command is unavailable")
	}
	if !stringInSlice(action, command.Actions) {
		return fmt.Errorf("invalid action %q", action)
	}
	return nil
}

func validateCatalogueRoomAction(form string, room string, action string) error {
	command, ok := homeCatalogue.command(form)
	if !ok {
		return fmt.Errorf("command is unavailable")
	}
	if !stringInSlice(room, command.Values.Room) {
		return fmt.Errorf("invalid room %q", room)
	}
	if !stringInSlice(action, command.Actions) {
		return fmt.Errorf("invalid action %q", action)
	}
	return nil
}

func validateCatalogueBrightness(form string, room string, percent int) error {
	command, ok := homeCatalogue.command(form)
	if !ok {
		return fmt.Errorf("command is unavailable")
	}
	if isRoomCatalogueForm(form) {
		if !stringInSlice(room, command.Values.Room) {
			return fmt.Errorf("invalid room %q", room)
		}
	} else if room != "" {
		return fmt.Errorf("invalid room %q", room)
	}
	if command.Values.Brightness == nil {
		return fmt.Errorf("brightness range is unavailable")
	}
	if percent < command.Values.Brightness.Minimum || percent > command.Values.Brightness.Maximum {
		return fmt.Errorf("invalid percent %d (must be between %d and %d)",
			percent, command.Values.Brightness.Minimum, command.Values.Brightness.Maximum)
	}
	return nil
}

func validateCatalogueColor(form string, room string) error {
	command, ok := homeCatalogue.command(form)
	if !ok {
		return fmt.Errorf("command is unavailable")
	}
	if isRoomCatalogueForm(form) {
		if !stringInSlice(room, command.Values.Room) {
			return fmt.Errorf("invalid room %q", room)
		}
	} else if room != "" {
		return fmt.Errorf("invalid room %q", room)
	}
	return nil
}

func isHexColor(value string) bool {
	if len(value) != 6 {
		return false
	}
	for _, character := range value {
		if (character < '0' || character > '9') &&
			(character < 'a' || character > 'f') &&
			(character < 'A' || character > 'F') {
			return false
		}
	}
	return true
}

func decodeNoArguments(arguments string) error {
	if strings.TrimSpace(arguments) == "" {
		return nil
	}
	var argumentsValue struct{}
	return decodeToolArguments(arguments, &argumentsValue)
}

// decodeToolArguments parses a tool call's JSON arguments. An empty arguments string is
// treated as an empty object because some models omit the argument object for tools that
// take none.
func decodeToolArguments(arguments string, destination any) error {
	if strings.TrimSpace(arguments) == "" {
		arguments = "{}"
	}
	if err := json.Unmarshal([]byte(arguments), destination); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	return nil
}

func validateEnum(field string, value string, allowed []string) error {
	for _, candidate := range allowed {
		if value == candidate {
			return nil
		}
	}
	return fmt.Errorf("invalid %s %q (must be one of %s)", field, value, strings.Join(allowed, ", "))
}

// buildHomeCommandURL builds the HOME_COMMAND_URL request URL for a command by setting
// the command query parameter. The URL is secret, so errors never include its value.
func buildHomeCommandURL(command string) (string, error) {
	if homeCommandURL == "" {
		return "", fmt.Errorf("home command URL is not configured")
	}
	parsed, err := url.Parse(homeCommandURL)
	if err != nil {
		return "", fmt.Errorf("invalid home command URL")
	}
	query := parsed.Query()
	query.Set("command", command)
	parsed.RawQuery = query.Encode()
	return parsed.String(), nil
}

// normalizedHomeEndpoint returns a canonical scheme://host[:port]/path key for
// matching shortcut URLs against HOME_COMMAND_URL, ignoring userinfo, query, fragment,
// host/scheme case and default ports. The path is kept exact apart from decoding
// percent-encoded unreserved characters because servers can route /hook and /hook/
// differently.
func normalizedHomeEndpoint(rawURL string) (string, bool) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", false
	}
	scheme := strings.ToLower(parsed.Scheme)
	host := strings.ToLower(parsed.Hostname())
	if scheme == "" || host == "" {
		return "", false
	}
	port := parsed.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	authority := host
	if port != "" {
		authority = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		authority = "[" + host + "]"
	}
	return scheme + "://" + authority + normalizedEscapedPath(parsed), true
}

func normalizedEscapedPath(parsed *url.URL) string {
	escapedPath := parsed.EscapedPath()
	if escapedPath == "" {
		return "/"
	}
	var builder strings.Builder
	builder.Grow(len(escapedPath))
	for index := 0; index < len(escapedPath); index++ {
		if escapedPath[index] == '%' && index+2 < len(escapedPath) {
			value, err := strconv.ParseUint(escapedPath[index+1:index+3], 16, 8)
			if err == nil && isUnreservedPathByte(byte(value)) {
				builder.WriteByte(byte(value))
				index += 2
				continue
			}
		}
		builder.WriteByte(escapedPath[index])
	}
	return builder.String()
}

func isUnreservedPathByte(value byte) bool {
	return (value >= 'A' && value <= 'Z') || (value >= 'a' && value <= 'z') ||
		(value >= '0' && value <= '9') || value == '-' || value == '.' ||
		value == '_' || value == '~'
}

func sameHomeAuthentication(candidate *url.URL, base *url.URL) bool {
	if candidate.User == nil || base.User == nil {
		return candidate.User == nil && base.User == nil
	}
	return candidate.User.String() == base.User.String()
}

// homeShortcutCommand reports whether shortcutURL is HOME_COMMAND_URL plus a single
// command query parameter, comparing the parsed URLs rather than string prefixes. It
// returns the command when it is. Rebuilding the URL requires the exact escaped path
// too; equivalent path encodings are still validated through the custom shortcut path.
func homeShortcutCommand(shortcutURL string) (string, bool) {
	if homeCommandURL == "" {
		return "", false
	}
	candidate, err := url.Parse(shortcutURL)
	if err != nil {
		return "", false
	}
	base, err := url.Parse(homeCommandURL)
	if err != nil {
		return "", false
	}
	if candidate.EscapedPath() != base.EscapedPath() {
		return "", false
	}
	candidateEndpoint, candidateOK := normalizedHomeEndpoint(shortcutURL)
	baseEndpoint, baseOK := normalizedHomeEndpoint(homeCommandURL)
	if !candidateOK || !baseOK || candidateEndpoint != baseEndpoint {
		return "", false
	}
	if !sameHomeAuthentication(candidate, base) {
		return "", false
	}
	candidateQuery, err := url.ParseQuery(candidate.RawQuery)
	if err != nil {
		return "", false
	}
	baseQuery, err := url.ParseQuery(base.RawQuery)
	if err != nil {
		return "", false
	}
	commands, ok := candidateQuery["command"]
	if !ok || len(commands) != 1 {
		return "", false
	}
	candidateQuery.Del("command")
	if candidateQuery.Encode() != baseQuery.Encode() {
		return "", false
	}
	return commands[0], true
}

// sameHomeCommandEndpoint reports whether shortcutURL points at the same base URL as
// HOME_COMMAND_URL, ignoring query, fragment, userinfo and default ports. A custom
// shortcut aimed at that endpoint must still have any command query values validated
// rather than bypassing home command validation through extra parameters or a fragment.
func sameHomeCommandEndpoint(shortcutURL string) bool {
	if homeCommandURL == "" {
		return false
	}
	candidateEndpoint, candidateOK := normalizedHomeEndpoint(shortcutURL)
	baseEndpoint, baseOK := normalizedHomeEndpoint(homeCommandURL)
	return candidateOK && baseOK && candidateEndpoint == baseEndpoint
}

func validateHomeCommandQuery(requestURL string) error {
	parsed, err := url.Parse(requestURL)
	if err != nil {
		return fmt.Errorf("invalid home command URL")
	}
	query, err := url.ParseQuery(parsed.RawQuery)
	if err != nil {
		return fmt.Errorf("invalid home command query")
	}
	for _, command := range query["command"] {
		if err := validateHomeCommand(command); err != nil {
			return err
		}
	}
	return nil
}

// validateShortcutRequestURL applies the shortcut command guard to a request URL,
// including redirect destinations. It also refuses command query parameters when no
// HOME_COMMAND_URL is configured.
func validateShortcutRequestURL(requestURL string) error {
	if homeCommandURL == "" {
		if shortcutHasCommandQuery(requestURL) {
			return fmt.Errorf("HOME_COMMAND_URL is not configured")
		}
		return nil
	}
	if command, ok := homeShortcutCommand(requestURL); ok {
		return validateHomeCommand(command)
	}
	if sameHomeCommandEndpoint(requestURL) {
		return validateHomeCommandQuery(requestURL)
	}
	return nil
}

func shortcutHasCommandQuery(shortcutURL string) bool {
	parsed, err := url.Parse(shortcutURL)
	if err != nil {
		return false
	}
	for _, field := range strings.Split(parsed.RawQuery, "&") {
		if field == "" {
			continue
		}
		key, _, _ := strings.Cut(field, "=")
		decodedKey, err := url.QueryUnescape(key)
		if err != nil {
			continue
		}
		if decodedKey == "command" {
			return true
		}
	}
	return false
}

// validateShortcutHomeQueries checks command query values on a shortcut URL that
// targets the HOME_COMMAND_URL endpoint when it is created or updated through the HTTP
// API. Placeholder templates use the same partial group checks as the model tools;
// expanded commands are validated again at execution time. Without HOME_COMMAND_URL,
// only shortcuts carrying a command query parameter are refused.
func validateShortcutHomeQueries(pattern *regexp.Regexp, shortcutURL string) error {
	if homeCommandURL == "" {
		if shortcutHasCommandQuery(shortcutURL) {
			return fmt.Errorf("HOME_COMMAND_URL is not configured")
		}
		return nil
	}
	if !sameHomeCommandEndpoint(shortcutURL) {
		return nil
	}
	parsed, err := url.Parse(shortcutURL)
	if err != nil {
		return fmt.Errorf("invalid shortcut URL")
	}
	query, err := url.ParseQuery(parsed.RawQuery)
	if err != nil {
		return fmt.Errorf("invalid home command query")
	}
	for _, command := range query["command"] {
		if err := validateShortcutCommand(pattern, command); err != nil {
			return fmt.Errorf("invalid home command: %w", err)
		}
	}
	return nil
}

// sendHomeCommand POSTs one command to HOME_COMMAND_URL as its query parameter. Gweet is
// one-way, so a 2xx only means the command was sent, not that it has run. The URL is a
// secret and is never included in errors or logs.
func sendHomeCommand(ctx context.Context, command string) error {
	requestURL, err := buildHomeCommandURL(command)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, requestURL, nil)
	if err != nil {
		return fmt.Errorf("invalid home command URL")
	}
	response, err := homeCommandClient.Do(request)
	if err != nil {
		// Transport error text can include the URL (for example a malformed redirect
		// Location), so report only a fixed message.
		return fmt.Errorf("request failed")
	}
	defer response.Body.Close()

	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("home command returned status %d", response.StatusCode)
	}
	return nil
}

// shortcutToolEntry is the model-facing view of one shortcut. Custom shortcuts have no
// command field and never include their URL.
type shortcutToolEntry struct {
	Index   int     `json:"index"`
	Regex   string  `json:"regex"`
	Command *string `json:"command,omitempty"`
	Custom  bool    `json:"custom,omitempty"`
}

// shortcutToolEntryFor converts a shortcut to its model-facing entry.
func shortcutToolEntryFor(index int, s shortcut) shortcutToolEntry {
	entry := shortcutToolEntry{Index: index, Regex: s.rawPattern}
	if command, ok := homeShortcutCommand(s.URL); ok {
		entry.Command = &command
	} else {
		entry.Custom = true
	}
	return entry
}

// validateShortcutAnchors verifies that a shortcut regex matches a whole utterance: the
// top-level syntax node must be a concatenation beginning with a start anchor and ending
// with an end anchor. String prefix/suffix checks alone would accept patterns such as
// ^movie|time$ and ^movie\$.
func validateShortcutAnchors(regex string) error {
	if !strings.HasPrefix(regex, "^") || !strings.HasSuffix(regex, "$") {
		return fmt.Errorf("regex must start with ^ and end with $")
	}
	parsed, err := syntax.Parse(regex, syntax.Perl)
	if err != nil {
		return fmt.Errorf("invalid regex: %w", err)
	}
	if parsed.Op != syntax.OpConcat || len(parsed.Sub) < 2 {
		return fmt.Errorf("regex must match the whole utterance (start with ^ and end with $)")
	}
	first := parsed.Sub[0]
	last := parsed.Sub[len(parsed.Sub)-1]
	if (first.Op != syntax.OpBeginText && first.Op != syntax.OpBeginLine) ||
		(last.Op != syntax.OpEndText && last.Op != syntax.OpEndLine) {
		return fmt.Errorf("regex must match the whole utterance (start with ^ and end with $)")
	}
	return nil
}

// shortcutPlaceholder is one capture reference found in a shortcut command template.
// number is -1 for a named placeholder and the group number otherwise.
type shortcutPlaceholder struct {
	name   string
	number int
}

// extractShortcutPlaceholder parses the $name or ${name} after a $, mirroring the rules
// regexp.Expand uses so validation accepts exactly what expansion understands.
func extractShortcutPlaceholder(text string) (string, int, string, bool) {
	if text == "" {
		return "", 0, "", false
	}
	brace := false
	if text[0] == '{' {
		brace = true
		text = text[1:]
	}
	end := 0
	for index := 0; index < len(text); {
		character, size := utf8.DecodeRuneInString(text[index:])
		if !unicode.IsLetter(character) && !unicode.IsDigit(character) && character != '_' {
			break
		}
		index += size
		end = index
	}
	if end == 0 {
		return "", 0, "", false
	}
	name := text[:end]
	if brace {
		if end >= len(text) || text[end] != '}' {
			return "", 0, "", false
		}
		end++
	}
	number := 0
	for index := 0; index < len(name); index++ {
		if name[index] < '0' || '9' < name[index] || number >= 1e8 {
			number = -1
			break
		}
		number = number*10 + int(name[index]) - '0'
	}
	// Leading zeros are not group numbers in regexp.Expand, so validate them as names.
	if name[0] == '0' && len(name) > 1 {
		number = -1
	}
	return name, number, text[end:], true
}

// shortcutPlaceholders returns every placeholder in template. $$ escapes a literal $,
// and malformed $ sequences are literal text, matching regexp.Expand.
func shortcutPlaceholders(template string) []shortcutPlaceholder {
	var placeholders []shortcutPlaceholder
	remaining := template
	for {
		_, after, found := strings.Cut(remaining, "$")
		if !found {
			break
		}
		remaining = after
		if strings.HasPrefix(remaining, "$") {
			remaining = remaining[1:]
			continue
		}
		name, number, rest, ok := extractShortcutPlaceholder(remaining)
		if !ok {
			continue
		}
		remaining = rest
		placeholders = append(placeholders, shortcutPlaceholder{name: name, number: number})
	}
	return placeholders
}

// validateShortcutCommand enforces the command rules for a shortcut: a command without
// placeholders must already be a valid home command, while a command with placeholders
// is accepted as a template if every placeholder refers to a group the regex defines.
// Expanded commands are checked again at match time.
func validateShortcutCommand(pattern *regexp.Regexp, command string) error {
	if homeCatalogue == nil {
		return fmt.Errorf("home commands are unavailable")
	}
	placeholders := shortcutPlaceholders(command)
	if len(placeholders) == 0 {
		return validateHomeCommand(command)
	}
	for _, placeholder := range placeholders {
		if placeholder.number >= 0 {
			if placeholder.number > pattern.NumSubexp() {
				return fmt.Errorf("placeholder %q refers to a missing group", placeholder.name)
			}
			continue
		}
		found := false
		for _, groupName := range pattern.SubexpNames() {
			if groupName == placeholder.name {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("placeholder %q refers to a missing named group", placeholder.name)
		}
	}
	return nil
}

// newHomeShortcut validates a regex and home command and builds the stored shortcut.
func newHomeShortcut(regex string, command string) (shortcut, error) {
	if err := validateShortcutAnchors(regex); err != nil {
		return shortcut{}, err
	}
	compiled, cleaned, err := compileShortcutPattern(regex)
	if err != nil {
		return shortcut{}, fmt.Errorf("invalid regex: %w", err)
	}
	if err := validateShortcutCommand(compiled, command); err != nil {
		return shortcut{}, err
	}
	shortcutURL, err := buildHomeCommandURL(command)
	if err != nil {
		return shortcut{}, err
	}
	return shortcut{Pattern: compiled, rawPattern: cleaned, URL: shortcutURL}, nil
}

// validateHomeCommand checks a stored, expanded or newly entered home command
// against the loaded catalogue, accepting the standard forms and the documented
// legacy equivalents. The building door is the only exception, and only when the
// catalogue is available.
func validateHomeCommand(command string) error {
	if homeCatalogue == nil {
		return fmt.Errorf("home commands are unavailable")
	}
	if command == "building door open" {
		return nil
	}
	if command == "computer wake" || command == "start zeus" {
		return validateCatalogueFormAction(formComputerWake, "wake")
	}
	if prefix, action, ok := splitCatalogueCommandAction(command, "on", "off"); ok {
		return validateCataloguePowerPrefix(prefix, action)
	}
	if prefix, action, ok := splitCatalogueCommandAction(command, "start", "dock"); ok {
		if prefix == "vacuum" {
			return validateCatalogueFormAction(formVacuumAction, action)
		}
	}
	if prefix, value, ok := strings.Cut(command, " brightness "); ok {
		percent, ok := parseBrightnessValue(value)
		if !ok {
			return fmt.Errorf("command %q is not a home command", command)
		}
		return validateCatalogueBrightnessPrefix(prefix, percent)
	}
	if prefix, value, ok := strings.Cut(command, " color "); ok {
		if !isValidCatalogueColorValue(value) {
			return fmt.Errorf("command %q is not a home command", command)
		}
		return validateCatalogueColorPrefix(prefix)
	}
	return fmt.Errorf("command %q is not a home command", command)
}

func splitCatalogueCommandAction(command string, actions ...string) (string, string, bool) {
	for _, action := range actions {
		suffix := " " + action
		if strings.HasSuffix(command, suffix) {
			return strings.TrimSuffix(command, suffix), action, true
		}
	}
	return "", "", false
}

func naturalRoomName(room string) string {
	switch room {
	case "livingroom":
		return "living room"
	case "middlebathroom":
		return "middle bathroom"
	default:
		return room
	}
}

func validateCataloguePowerPrefix(prefix string, action string) error {
	switch prefix {
	case "christmas tree":
		return validateCatalogueFormAction(formChristmasTreePower, action)
	case "tv", "livingroom tv":
		return validateCatalogueFormAction(formTVPower, action)
	case "printer":
		return validateCatalogueFormAction(formPrinterPower, action)
	case "vacuum":
		if action == "on" {
			action = "start"
		} else {
			action = "dock"
		}
		return validateCatalogueFormAction(formVacuumAction, action)
	case "automation":
		return validateCatalogueFormAction(formGlobalAutomation, action)
	case "all lights":
		return validateCatalogueFormAction(formAllLightsPower, action)
	case "living room ceiling", "livingroom light", "livingroom lights":
		return validateCatalogueFormAction(formLivingRoomCeilingPower, action)
	case "livingroom lamp", "living room lamp":
		return validateCatalogueRoomAction(formRoomLightPower, "living room", action)
	}
	if prefix == "auto" {
		return validateCatalogueFormAction(formGlobalAutomation, action)
	}
	if room, ok := strings.CutPrefix(prefix, "auto "); ok {
		return validateCatalogueRoomAction(formRoomAutomation, naturalRoomName(room), action)
	}
	if room, ok := strings.CutSuffix(prefix, " automation"); ok {
		return validateCatalogueRoomAction(formRoomAutomation, naturalRoomName(room), action)
	}
	if room, ok := strings.CutSuffix(prefix, " light"); ok {
		return validateCatalogueRoomAction(formRoomLightPower, naturalRoomName(room), action)
	}
	if room, ok := strings.CutSuffix(prefix, " lights"); ok {
		return validateCatalogueRoomAction(formRoomLightPower, naturalRoomName(room), action)
	}
	return fmt.Errorf("command is not a home command")
}

func validateCatalogueBrightnessPrefix(prefix string, percent int) error {
	switch prefix {
	case "living room ceiling", "livingroom light", "livingroom lights":
		return validateCatalogueBrightness(formLivingRoomCeilingBrightness, "", percent)
	}
	if room, ok := strings.CutSuffix(prefix, " light"); ok {
		return validateCatalogueBrightness(formRoomLightBrightness, naturalRoomName(room), percent)
	}
	if room, ok := strings.CutSuffix(prefix, " lights"); ok {
		return validateCatalogueBrightness(formRoomLightBrightness, naturalRoomName(room), percent)
	}
	return fmt.Errorf("command is not a home command")
}

func validateCatalogueColorPrefix(prefix string) error {
	switch prefix {
	case "living room ceiling", "livingroom light", "livingroom lights":
		return validateCatalogueColor(formLivingRoomCeilingColor, "")
	}
	if room, ok := strings.CutSuffix(prefix, " light"); ok {
		return validateCatalogueColor(formRoomLightColor, naturalRoomName(room))
	}
	if room, ok := strings.CutSuffix(prefix, " lights"); ok {
		return validateCatalogueColor(formRoomLightColor, naturalRoomName(room))
	}
	return fmt.Errorf("command is not a home command")
}

var legacyCatalogueColorPattern = regexp.MustCompile(
	`^[0-9.]+,[0-9.]+ [0-9A-Fa-f]{6} [0-9.]+,[0-9.]+,[0-9.]+$`,
)

func isValidCatalogueColorValue(value string) bool {
	return isHexColor(value) || legacyCatalogueColorPattern.MatchString(value)
}

func parseBrightnessValue(value string) (int, bool) {
	if value == "" {
		return 0, false
	}
	percent := 0
	for _, character := range value {
		digit, ok := decimalDigitValue(character)
		if !ok {
			return 0, false
		}
		percent = percent*10 + digit
		if percent > 100 {
			return 0, false
		}
	}
	return percent, true
}

func decimalDigitValue(character rune) (int, bool) {
	if character >= '0' && character <= '9' {
		return int(character - '0'), true
	}
	if character <= 0xFFFF {
		for _, block := range unicode.Nd.R16 {
			if block.Stride == 0 || uint16(character) < block.Lo || uint16(character) > block.Hi {
				continue
			}
			return int((uint16(character) - block.Lo) / block.Stride % 10), true
		}
		return 0, false
	}
	for _, block := range unicode.Nd.R32 {
		if block.Stride == 0 || uint32(character) < block.Lo || uint32(character) > block.Hi {
			continue
		}
		return int((uint32(character) - block.Lo) / block.Stride % 10), true
	}
	return 0, false
}

// executeShortcutToolCall validates and carries out one shortcut management tool call.
// Failures are returned as a failed tool result and never write the shortcuts file.
func executeShortcutToolCall(toolCall chatToolCall) string {
	statusToolCalls.Add(1)
	if shortcutsFilePath == "" {
		return "failed: shortcuts are not enabled"
	}
	switch toolCall.Function.Name {
	case "list_shortcuts":
		var arguments struct{}
		if err := decodeToolArguments(toolCall.Function.Arguments, &arguments); err != nil {
			return "failed: " + err.Error()
		}
		return listShortcutsTool()
	case "create_shortcut":
		var arguments struct {
			Regex   string `json:"regex"`
			Command string `json:"command"`
		}
		if err := decodeToolArguments(toolCall.Function.Arguments, &arguments); err != nil {
			return "failed: " + err.Error()
		}
		return createShortcutTool(arguments.Regex, arguments.Command)
	case "update_shortcut":
		var arguments struct {
			Index   *int   `json:"index"`
			Regex   string `json:"regex"`
			Command string `json:"command"`
		}
		if err := decodeToolArguments(toolCall.Function.Arguments, &arguments); err != nil {
			return "failed: " + err.Error()
		}
		if arguments.Index == nil {
			return "failed: index is required"
		}
		return updateShortcutTool(*arguments.Index, arguments.Regex, arguments.Command)
	case "delete_shortcut":
		var arguments struct {
			Index *int `json:"index"`
		}
		if err := decodeToolArguments(toolCall.Function.Arguments, &arguments); err != nil {
			return "failed: " + err.Error()
		}
		if arguments.Index == nil {
			return "failed: index is required"
		}
		return deleteShortcutTool(*arguments.Index)
	default:
		return fmt.Sprintf("failed: unknown shortcut tool %q", toolCall.Function.Name)
	}
}

func listShortcutsTool() string {
	shortcutsMutex.Lock()
	loaded, err := loadShortcuts(shortcutsFilePath)
	if err != nil {
		shortcutsMutex.Unlock()
		return "failed: " + err.Error()
	}
	shortcuts = loaded
	entries := make([]shortcutToolEntry, len(loaded))
	for index, s := range loaded {
		entries[index] = shortcutToolEntryFor(index, s)
	}
	shortcutsMutex.Unlock()

	data, err := json.Marshal(entries)
	if err != nil {
		return "failed: marshal shortcuts: " + err.Error()
	}
	return string(data)
}

func createShortcutTool(regex string, command string) string {
	newShortcut, err := newHomeShortcut(regex, command)
	if err != nil {
		return "failed: " + err.Error()
	}
	shortcutsMutex.Lock()
	defer shortcutsMutex.Unlock()
	loaded, err := loadShortcuts(shortcutsFilePath)
	if err != nil {
		return "failed: " + err.Error()
	}
	index := len(loaded)
	loaded = append(loaded, newShortcut)
	if err := saveShortcuts(shortcutsFilePath, loaded); err != nil {
		return "failed: " + err.Error()
	}
	shortcuts = loaded
	log.Printf("shortcut created at index %d with regex %q and command %q", index, newShortcut.rawPattern, command)
	return fmt.Sprintf("created shortcut at index %d", index)
}

func updateShortcutTool(index int, regex string, command string) string {
	newShortcut, err := newHomeShortcut(regex, command)
	if err != nil {
		return "failed: " + err.Error()
	}
	shortcutsMutex.Lock()
	defer shortcutsMutex.Unlock()
	loaded, err := loadShortcuts(shortcutsFilePath)
	if err != nil {
		return "failed: " + err.Error()
	}
	if index < 0 || index >= len(loaded) {
		return fmt.Sprintf("failed: index %d out of range", index)
	}
	if _, ok := homeShortcutCommand(loaded[index].URL); !ok {
		return fmt.Sprintf("failed: shortcut at index %d is a custom shortcut and cannot be updated", index)
	}
	loaded[index] = newShortcut
	if err := saveShortcuts(shortcutsFilePath, loaded); err != nil {
		return "failed: " + err.Error()
	}
	shortcuts = loaded
	log.Printf("shortcut updated at index %d with regex %q and command %q", index, newShortcut.rawPattern, command)
	return fmt.Sprintf("updated shortcut at index %d", index)
}

func deleteShortcutTool(index int) string {
	shortcutsMutex.Lock()
	defer shortcutsMutex.Unlock()
	loaded, err := loadShortcuts(shortcutsFilePath)
	if err != nil {
		return "failed: " + err.Error()
	}
	if index < 0 || index >= len(loaded) {
		return fmt.Sprintf("failed: index %d out of range", index)
	}
	command, ok := homeShortcutCommand(loaded[index].URL)
	if !ok {
		return fmt.Sprintf("failed: shortcut at index %d is a custom shortcut and cannot be deleted", index)
	}
	deleted := loaded[index]
	loaded = append(loaded[:index], loaded[index+1:]...)
	if err := saveShortcuts(shortcutsFilePath, loaded); err != nil {
		return "failed: " + err.Error()
	}
	shortcuts = loaded
	log.Printf("shortcut deleted at index %d with regex %q and command %q", index, deleted.rawPattern, command)
	return fmt.Sprintf("deleted shortcut at index %d", index)
}

// runPipelineResponse waits for the finalized transcript from the Soniox realtime STT
// WebSocket, requests a reply, and sends the remaining pipeline events to the device.
// When the reply text is non-empty, it opens the TTS audio stream and the device plays
// ttsResponseURL; otherwise the device plays ttsURL (tone.wav). On any failure it plays
// errorURL with a VOICE_ASSISTANT_ERROR event. On the first write error, it stops sending
// further events and returns immediately.
func runPipelineResponse(writer io.Writer, pipeline *pipelineState, connection *connectionState, ttsURL string, errorURL string, ttsResponseURL string) error {
	if err := sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_STT_VAD_END, nil); err != nil {
		return err
	}

	transcript, transcriptErr := waitForTranscript(pipeline)
	closeSTTWorker(pipeline)

	if transcriptErr != nil {
		log.Printf("STT error: %v", transcriptErr)
		statusErrors.Add(1)
		if err := sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_ERROR, []*api.VoiceAssistantEventData{
			{Name: "code", Value: "pipeline-error"},
			{Name: "message", Value: transcriptErr.Error()},
		}); err != nil {
			return err
		}
		if err := sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_TTS_START, nil); err != nil {
			return err
		}
		if err := sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_TTS_END, []*api.VoiceAssistantEventData{
			{Name: "url", Value: errorURL},
		}); err != nil {
			return err
		}
		return sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_END, nil)
	}

	if strings.TrimSpace(transcript) == "" {
		log.Printf("STT returned empty transcript, playing error sound")
		statusErrors.Add(1)
		if err := sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_STT_END, []*api.VoiceAssistantEventData{
			{Name: "text", Value: ""},
		}); err != nil {
			return err
		}
		if err := sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_ERROR, []*api.VoiceAssistantEventData{
			{Name: "code", Value: "stt-no-text-recognized"},
			{Name: "message", Value: "No text recognized"},
		}); err != nil {
			return err
		}
		if err := sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_TTS_START, nil); err != nil {
			return err
		}
		if err := sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_TTS_END, []*api.VoiceAssistantEventData{
			{Name: "url", Value: errorURL},
		}); err != nil {
			return err
		}
		return sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_END, nil)
	}

	log.Printf("transcript: %q", transcript)

	if err := sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_STT_END, []*api.VoiceAssistantEventData{
		{Name: "text", Value: transcript},
	}); err != nil {
		return err
	}

	// Volume commands are handled here, before shortcuts, so that no shortcut or reply
	// backend is ever consulted for them.
	switch command, level := parseVolumeCommand(transcript); command {
	case volumeCommandNone:
		if strings.Contains(strings.ToLower(transcript), "volume") {
			// A command we did not recognise is worth a log line: it shows what the speech
			// recognizer makes of the numbers and phrasings people actually use, which is
			// what decides which forms to accept.
			log.Printf("transcript mentions volume but matches no volume command: %q", transcript)
		}
	default:
		return applyVolumeCommand(writer, connection, command, level, ttsURL, errorURL)
	}

	// Check shortcuts before the reply backend. If a shortcut matches, skip the backend
	// entirely.
	if matched, err := tryShortcut(transcript); matched {
		if err != nil {
			log.Printf("shortcut error: %v", err)
			return sendPipelineError(writer, err.Error(), errorURL)
		}
		// Shortcut succeeded: play the tone and end the run.
		return playTone(writer, ttsURL)
	}

	responseText, listen, err := connection.requestReply(transcript)
	if err != nil {
		log.Printf("chat request error: %v", err)
		return sendPipelineError(writer, err.Error(), errorURL)
	}

	playbackURL := ttsURL
	var pendingStream io.ReadCloser
	continueConversation := listen
	if !listen && connection.backend != nil && !connection.backend.Tools && isQuestion(responseText) {
		continueConversation = true
	}
	if responseText != "" {
		stream, err := openTTSSpeechStream(responseText)
		if err != nil {
			log.Printf("openTTSSpeechStream error, falling back to tone.wav: %v", err)
		} else {
			setPendingTTSStream(connection.deviceName, stream)
			connection.publishedTTSStream = stream
			pendingStream = stream
			playbackURL = ttsResponseURL
			statusTTSReplies.Add(1)
		}
	}

	// A write failure before TTS_END means the device never learns to fetch the audio,
	// so the stream would sit unread until the next reply replaces it. Clearing
	// pendingStream after a successful TTS_END hands ownership to the device and keeps
	// this cleanup from closing the stream the handler is relaying.
	defer func() { discardPendingTTSStream(connection.deviceName, pendingStream) }()

	if err := sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_INTENT_START, nil); err != nil {
		return err
	}
	// The conversation only continues when the reply is played: a question or reply
	// whose synthesis failed is followed by the tone, which gives the user nothing to
	// answer.
	if continueConversation && pendingStream != nil {
		log.Printf("reply continues the conversation")
	} else {
		continueConversation = false
	}
	if err := sendIntentEnd(writer, continueConversation); err != nil {
		return err
	}
	if err := sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_TTS_START, []*api.VoiceAssistantEventData{
		{Name: "text", Value: responseText},
	}); err != nil {
		return err
	}
	if err := sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_TTS_END, []*api.VoiceAssistantEventData{
		{Name: "url", Value: playbackURL},
	}); err != nil {
		return err
	}
	pendingStream = nil
	return sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_END, nil)
}

// playTone ends a run that needs no spoken answer by playing the confirmation tone:
// the device hears an intent run and finish without text, then plays ttsURL.
func playTone(writer io.Writer, ttsURL string) error {
	if err := sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_INTENT_START, nil); err != nil {
		return err
	}
	if err := sendIntentEnd(writer, false); err != nil {
		return err
	}
	if err := sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_TTS_START, nil); err != nil {
		return err
	}
	if err := sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_TTS_END, []*api.VoiceAssistantEventData{
		{Name: "url", Value: ttsURL},
	}); err != nil {
		return err
	}
	return sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_END, nil)
}

// sendPipelineError ends a run that failed by playing the error sound: it ends the
// conversation, reports the failure to the device as an error event, which also stops
// the device whatever state it is in, and sends it to errorURL.
//
// The INTENT_END comes first and is not optional: it is what clears a stale
// continue_conversation flag on the device (see sendIntentEnd), and the error event
// alone would leave it set.
func sendPipelineError(writer io.Writer, message string, errorURL string) error {
	statusErrors.Add(1)
	if err := sendIntentEnd(writer, false); err != nil {
		return err
	}
	if err := sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_ERROR, []*api.VoiceAssistantEventData{
		{Name: "code", Value: "pipeline-error"},
		{Name: "message", Value: message},
	}); err != nil {
		return err
	}
	if err := sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_TTS_START, nil); err != nil {
		return err
	}
	if err := sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_TTS_END, []*api.VoiceAssistantEventData{
		{Name: "url", Value: errorURL},
	}); err != nil {
		return err
	}
	return sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_END, nil)
}

// volumeCommand is a change to the device's volume asked for by voice.
type volumeCommand int

const (
	// volumeCommandNone means the transcript is not a volume command.
	volumeCommandNone volumeCommand = iota
	volumeCommandUp
	volumeCommandDown
	// volumeCommandSet asks for a specific level, which parseVolumeCommand returns with it.
	volumeCommandSet
)

// volumeStep is how far "volume up" and "volume down" move the volume: one eleventh of
// the device's 0.0 to 1.0 scale, matching the 0 to 11 spoken scale.
const volumeStep = 1.0 / 11

var volumeCommandPatterns = []struct {
	pattern *regexp.Regexp
	command volumeCommand
}{
	{regexp.MustCompile(`^(?:volume up|louder)$`), volumeCommandUp},
	{regexp.MustCompile(`^(?:volume down|quieter|softer)$`), volumeCommandDown},
	{regexp.MustCompile(`^(?:set (?:the )?volume to|volume) (\d+)$`), volumeCommandSet},
}

// parseVolumeCommand finds the volume command in a transcript, if there is one. The
// transcript is compared as a whole, in lower case, without surrounding whitespace or
// trailing punctuation, so "Volume up." is the same command as "volume up". It returns
// the command and, for a set command, the level asked for on the device's 0.0 to 1.0
// scale. The spoken number is on a 0 to 11 scale, so the level is the number divided by
// 11. The level can be above 1.0: a number above 11 is still a command, just one that
// cannot be carried out. Percentages are not volume commands, so "volume 5%" and
// "volume 5 percent" return volumeCommandNone and fall through to shortcuts and the
// chat backend.
func parseVolumeCommand(transcript string) (volumeCommand, float32) {
	lowered := strings.ToLower(strings.TrimSpace(transcript))
	// "%" is punctuation, so stripping trailing punctuation below would turn "volume 5%"
	// into "volume 5" and accept a percentage; refuse it before that happens.
	if strings.Contains(lowered, "%") {
		return volumeCommandNone, 0
	}
	normalised := strings.TrimRightFunc(lowered, unicode.IsPunct)
	// Whitespace before stripped punctuation is left behind by it ("50 ." becomes
	// "50 "), and it would stop the pattern from matching.
	normalised = strings.TrimRightFunc(normalised, unicode.IsSpace)
	for _, candidate := range volumeCommandPatterns {
		matches := candidate.pattern.FindStringSubmatch(normalised)
		if matches == nil {
			continue
		}
		if candidate.command == volumeCommandSet {
			// The digits need no checking: ParseFloat reads leading zeroes as the number
			// they spell out, and a number too large to represent comes back as infinity,
			// which is a level above 1 like any other.
			level, _ := strconv.ParseFloat(matches[1], 64)
			return volumeCommandSet, float32(level / 11)
		}
		return candidate.command, 0
	}
	return volumeCommandNone, 0
}

// applyVolumeCommand carries out a volume command on the device's media player and
// ends the run with the confirmation tone, or with the error sound when the command
// cannot be carried out. connection is updated to the state the command asks for, so
// that a second command said before the device has reported the new state builds on the
// result of the first.
func applyVolumeCommand(writer io.Writer, connection *connectionState, command volumeCommand, level float32, ttsURL string, errorURL string) error {
	if connection.mediaPlayerKey == 0 {
		log.Printf("volume command %d refused: the device has no media player", command)
		return sendPipelineError(writer, "The device has no media player to set the volume of", errorURL)
	}

	request := &api.MediaPlayerCommandRequest{Key: connection.mediaPlayerKey}
	switch command {
	case volumeCommandUp, volumeCommandDown:
		if !connection.mediaPlayerVolumeKnown {
			log.Printf("volume command %d refused: the device has not reported its volume yet", command)
			return sendPipelineError(writer, "The volume is not known yet", errorURL)
		}
		level = connection.mediaPlayerVolume + volumeStep
		if command == volumeCommandDown {
			level = connection.mediaPlayerVolume - volumeStep
		}
	case volumeCommandSet:
		if level > 1 {
			// %g rather than %f: an absurd number of digits parses to infinity.
			log.Printf("volume command refused: level %g is above 1, which is volume 11", level)
			return sendPipelineError(writer, "The volume cannot be above 11", errorURL)
		}
	}

	level = min(max(level, 0), 1)
	request.HasVolume = true
	request.Volume = level

	if err := sendMessage(writer, messageTypeMediaPlayerCommandRequest, request); err != nil {
		return err
	}
	log.Printf("volume command %d sent to media player %d", command, connection.mediaPlayerKey)

	connection.mediaPlayerVolume = level
	connection.mediaPlayerVolumeKnown = true
	return playTone(writer, ttsURL)
}

// sendIntentEnd sends the INTENT_END event with an explicit continue_conversation value.
//
// The value must always be sent, including "0". ESPHome keeps its continue_conversation_
// flag until an INTENT_END event gives it a new value: a follow-up turn is started by the
// device itself, not by a start request that could reset it. A run that ends without an
// INTENT_END carrying the value would therefore leave the device asking for the next
// utterance without the wake word, over and over, even after a reply that is not a
// question.
//
// Error paths need it too: the ERROR event does not clear the flag on the device, and
// the error sound they play goes through the same finished state that starts a follow-up
// turn, so an error would hand the stale "1" of an earlier question on to a turn nobody
// asked for.
func sendIntentEnd(writer io.Writer, continueConversation bool) error {
	value := "0"
	if continueConversation {
		value = "1"
	}
	return sendEvent(writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_INTENT_END, []*api.VoiceAssistantEventData{
		{Name: "continue_conversation", Value: value},
	})
}

// questionMarks are the characters that end a question. Alongside the ASCII and the
// full-width question marks, both semicolons are accepted: Greek text asks a question
// with the ASCII semicolon, and U+037E is the code point reserved for the same mark.
// The cost is that an English reply that happens to end in a semicolon is treated
// as a question as well.
const questionMarks = "?？\u037e;"

// isClosingPunctuation reports whether r may sit between a reply's question mark and the
// end of the text: a closing bracket (Unicode category Pe), a closing quotation mark
// (category Pf), or one of the straight quotes ASCII offers for both purposes.
func isClosingPunctuation(r rune) bool {
	return unicode.Is(unicode.Pe, r) || unicode.Is(unicode.Pf, r) || r == '"' || r == '\''
}

// isQuestion reports whether a reply asks the user something. It looks at the
// last character that is neither whitespace nor closing punctuation, so a question
// wrapped in quotes or followed by a closing bracket still counts.
func isQuestion(text string) bool {
	runes := []rune(text)
	for len(runes) > 0 {
		last := runes[len(runes)-1]
		if unicode.IsSpace(last) || isClosingPunctuation(last) {
			runes = runes[:len(runes)-1]
			continue
		}
		return strings.ContainsRune(questionMarks, last)
	}
	return false
}

// handleTTSAudio streams the pending TTS audio of the device named in the URL path
// (/tts/<device-name>.mp3) to the device. The stream is copied in chunks with a flush
// after each one so playback starts before the TTS provider finishes generating the
// reply, and it is closed when the transfer ends or the device disconnects. A path
// without the ".mp3" suffix, one that names no device, or a device with no reply waiting
// is a 404.
func handleTTSAudio(w http.ResponseWriter, r *http.Request) {
	// The mux has unescaped the segment, so a device name that needed escaping in the
	// URL (built with url.PathEscape) arrives here in its original form.
	file := r.PathValue("file")
	if !strings.HasSuffix(file, ".mp3") {
		http.NotFound(w, r)
		return
	}
	stream := takePendingTTSStream(strings.TrimSuffix(file, ".mp3"))
	if stream == nil {
		http.NotFound(w, r)
		return
	}
	defer stream.Close()

	// The handler can block in Read until Soniox produces more audio, so closing the
	// upstream stream when the device goes away is the only way to stop the transfer
	// promptly; writes alone only fail once there is something to write.
	stopClose := context.AfterFunc(r.Context(), func() { stream.Close() })
	defer stopClose()

	w.Header().Set("Content-Type", "audio/mpeg")
	flusher, _ := w.(http.Flusher)

	buffer := make([]byte, 32*1024)
	for {
		read, err := stream.Read(buffer)
		if read > 0 {
			if _, writeErr := w.Write(buffer[:read]); writeErr != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if err != nil {
			if err != io.EOF {
				log.Printf("stream TTS audio: %v", err)
			}
			return
		}
	}
}

// openTTSSpeechStream starts a streaming Soniox TTS request and returns the response body
// once the headers arrive. The caller owns the returned stream and must close it. Using a
// streaming endpoint lets the device start playing while the rest of the reply is still
// being generated.
func openTTSSpeechStream(text string) (io.ReadCloser, error) {
	settingsMutex.RLock()
	speed := currentSettings.TtsSpeed
	language := currentSettings.SttLanguage
	settingsMutex.RUnlock()

	headers := map[string]string{
		"Content-Type":  "application/json",
		"Authorization": "Bearer " + sonioxAPIKey,
	}
	payload := map[string]interface{}{
		"model":        "tts-rt-v2",
		"text":         text,
		"voice":        sonioxVoice,
		"language":     language,
		"audio_format": "mp3",
		"speed":        speed,
	}

	payloadBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal TTS payload: %w", err)
	}
	log.Printf("TTS request payload: %s", payloadBytes)

	request, err := http.NewRequest("POST", sonioxTTSEndpoint, bytes.NewReader(payloadBytes))
	if err != nil {
		return nil, fmt.Errorf("create TTS request: %w", err)
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}

	return doTTSRequest(request)
}

// doTTSRequest performs a prepared TTS request and returns the response body on a 200.
// Any other status gets a bounded diagnostic body and an error, and the body is always
// closed on failure so the connection is not leaked.
func doTTSRequest(request *http.Request) (io.ReadCloser, error) {
	response, err := ttsClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("TTS request: %w", err)
	}

	if response.StatusCode != http.StatusOK {
		// ResponseHeaderTimeout only covers the headers, so a stalled error body would
		// block the pipeline indefinitely. Keep the diagnostic body, but bound both its
		// size and the time spent reading it; the status code alone is enough to know
		// the reply falls back to the tone.
		stopClose := time.AfterFunc(2*time.Second, func() { response.Body.Close() })
		responseBody, err := io.ReadAll(io.LimitReader(response.Body, 4*1024))
		stopClose.Stop()
		response.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("TTS API returned status %d: read error body: %w", response.StatusCode, err)
		}
		return nil, fmt.Errorf("TTS API returned status %d: %s", response.StatusCode, responseBody)
	}

	return response.Body, nil
}

// sendEvent sends a VoiceAssistantEventResponse with the given event type and optional data.
func sendEvent(writer io.Writer, eventType api.VoiceAssistantEvent, data []*api.VoiceAssistantEventData) error {
	log.Printf("sending event %s", eventType)
	return sendMessage(writer, messageTypeVoiceAssistantEventResponse, &api.VoiceAssistantEventResponse{
		EventType: eventType,
		Data:      data,
	})
}
