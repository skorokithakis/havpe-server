package main

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"havpe-server/api"
)

const (
	liveWAVSampleRate        = 24000
	liveWAVChannels          = 1
	liveWAVBitsPerSample     = 16
	livePlaybackPaceInterval = 20 * time.Millisecond
	livePlaybackWriteTimeout = 5 * time.Second
	livePlaybackDrainTime    = time.Second
)

// livePlaybackFetchTimeout bounds how long a device may take to fetch a live
// session's playback URL. The firmware's own playback start timeout is 15 seconds;
// giving it a little more lets the device report its own failure first, while still
// releasing the session and URL if it never fetches.
var livePlaybackFetchTimeout = 20 * time.Second

var (
	livePlaybackStreams      = map[string]*livePlaybackStream{}
	livePlaybackStreamsMutex sync.Mutex
)

type liveRun struct {
	connection  *connectionState
	writer      io.Writer
	deviceName  string
	session     *liveSession
	playback    *livePlaybackStream
	token       string
	url         string
	cleanupOnce sync.Once
}

// createLiveRun starts the Gemini session and registers a single-use playback URL for
// it, but does not publish the run as the connection's active run yet. The caller does
// that atomically with replacing any old run, sends VoiceAssistantResponse and
// RUN_START, then starts the monitor.
func createLiveRun(connection *connectionState, writer io.Writer, backend *chatBackend, deviceName string) (*liveRun, error) {
	session, err := newLiveSession(liveSessionConfig{
		backend:    backend,
		deviceName: deviceName,
	})
	if err != nil {
		return nil, err
	}
	run := &liveRun{
		connection: connection,
		writer:     writer,
		deviceName: deviceName,
		session:    session,
	}
	run.playback = newLivePlaybackStream(session, deviceName,
		func() {
			log.Printf("Gemini Live session for device %q: playback connection ended, ending session", deviceName)
			run.end(true, "")
		},
		func() {
			log.Printf("Gemini Live session for device %q: playback URL was never fetched, ending session", deviceName)
			run.end(true, "")
		},
	)
	token, err := registerLivePlaybackStream(run.playback)
	if err != nil {
		run.playback.close()
		session.stop()
		return nil, err
	}
	run.token = token
	baseURL := strings.TrimRight(connection.baseURL, "/")
	run.url = baseURL + "/live/" + url.PathEscape(token) + ".wav"
	session.setPlaybackIdle(func() bool {
		return run.playback.idle()
	})
	return run, nil
}

func (run *liveRun) startMonitor() {
	go func() {
		<-run.session.done()
		if err := run.session.err(); err != nil {
			run.end(true, err.Error())
		} else {
			run.end(true, "")
		}
	}()
}

// end stops the run. It cancels the session and playback resources before sending
// ERROR (when errorMessage is non-empty) and RUN_END, so a blocked device write cannot
// delay teardown. liveMutex is held across both, preserving event serialization before
// any replacement RUN_START and preventing stale events after teardown.
func (run *liveRun) end(sendRunEnd bool, errorMessage string) {
	run.connection.liveMutex.Lock()
	defer run.connection.liveMutex.Unlock()
	active := run.connection.activeLive == run
	if active {
		run.connection.activeLive = nil
	}
	run.cleanup()
	if !active || run.connection.connectionClosing {
		return
	}
	if errorMessage != "" {
		if err := sendEvent(run.writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_ERROR, []*api.VoiceAssistantEventData{
			{Name: "code", Value: "live-session-error"},
			{Name: "message", Value: errorMessage},
		}); err != nil {
			log.Printf("Gemini Live session for device %q: send ERROR event: %v", run.deviceName, err)
		}
	}
	if sendRunEnd {
		if err := sendEvent(run.writer, api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_END, nil); err != nil {
			log.Printf("Gemini Live session for device %q: send RUN_END: %v", run.deviceName, err)
		}
	}
}

func (run *liveRun) cleanup() {
	run.cleanupOnce.Do(func() {
		if run.playback != nil {
			run.playback.close()
		}
		if run.token != "" {
			discardLivePlaybackStream(run.token, run.playback)
		}
		if run.session != nil {
			run.session.stop()
		}
	})
}

func (connection *connectionState) detachActiveLive() *liveRun {
	connection.liveMutex.Lock()
	run := connection.activeLive
	connection.activeLive = nil
	connection.liveMutex.Unlock()
	return run
}

func (connection *connectionState) cleanupActiveLive() {
	if run := connection.detachActiveLive(); run != nil {
		run.cleanup()
	}
}

// livePlaybackStream serves one live session's continuous 24 kHz mono WAV stream and
// tracks its fetch timeout and disconnect state. The WAV header declares an unknown
// data length (the firmware's WAV decoder treats a stream this way). Silence is written
// at wall-clock pace between model turns; the lead is at most one pace interval and a
// slow client resets the schedule instead of receiving a catch-up burst.
type livePlaybackStream struct {
	session        *liveSession
	deviceName     string
	onDisconnect   func()
	onNeverFetched func()
	paceInterval   time.Duration
	fetchTimeout   time.Duration

	stateMutex sync.Mutex
	stopped    bool
	fetched    bool
	stop       chan struct{}
	stopOnce   sync.Once
	fetchTimer *time.Timer

	current         []byte
	currentOffset   int
	hasAudioPending atomic.Bool
	lastAudioWrite  atomic.Int64
}

func newLivePlaybackStream(session *liveSession, deviceName string, onDisconnect, onNeverFetched func()) *livePlaybackStream {
	stream := &livePlaybackStream{
		session:        session,
		deviceName:     deviceName,
		onDisconnect:   onDisconnect,
		onNeverFetched: onNeverFetched,
		paceInterval:   livePlaybackPaceInterval,
		fetchTimeout:   livePlaybackFetchTimeout,
		stop:           make(chan struct{}),
	}
	if stream.fetchTimeout > 0 {
		stream.fetchTimer = time.AfterFunc(stream.fetchTimeout, func() {
			stream.stateMutex.Lock()
			fetched := stream.fetched
			stopped := stream.stopped
			stream.stateMutex.Unlock()
			if fetched || stopped {
				return
			}
			if stream.onNeverFetched != nil {
				stream.onNeverFetched()
			}
		})
	}
	return stream
}

func registerLivePlaybackStream(stream *livePlaybackStream) (string, error) {
	for {
		var tokenBytes [16]byte
		if _, err := rand.Read(tokenBytes[:]); err != nil {
			return "", fmt.Errorf("generate live playback token: %w", err)
		}
		token := hex.EncodeToString(tokenBytes[:])
		livePlaybackStreamsMutex.Lock()
		if livePlaybackStreams[token] == nil {
			livePlaybackStreams[token] = stream
			livePlaybackStreamsMutex.Unlock()
			return token, nil
		}
		livePlaybackStreamsMutex.Unlock()
	}
}

func takeLivePlaybackStream(token string) *livePlaybackStream {
	livePlaybackStreamsMutex.Lock()
	defer livePlaybackStreamsMutex.Unlock()
	stream := livePlaybackStreams[token]
	delete(livePlaybackStreams, token)
	return stream
}

func discardLivePlaybackStream(token string, stream *livePlaybackStream) {
	livePlaybackStreamsMutex.Lock()
	defer livePlaybackStreamsMutex.Unlock()
	if livePlaybackStreams[token] == stream {
		delete(livePlaybackStreams, token)
	}
}

func (stream *livePlaybackStream) markFetched() bool {
	stream.stateMutex.Lock()
	defer stream.stateMutex.Unlock()
	if stream.stopped || stream.fetched {
		return false
	}
	stream.fetched = true
	if stream.fetchTimer != nil {
		stream.fetchTimer.Stop()
	}
	return true
}

func (stream *livePlaybackStream) close() {
	stream.stopOnce.Do(func() {
		stream.stateMutex.Lock()
		stream.stopped = true
		if stream.fetchTimer != nil {
			stream.fetchTimer.Stop()
		}
		stream.stateMutex.Unlock()
		close(stream.stop)
	})
}

func (stream *livePlaybackStream) idle() bool {
	if stream.hasAudioPending.Load() {
		return false
	}
	last := stream.lastAudioWrite.Load()
	if last != 0 && time.Since(time.Unix(0, last)) < stream.paceInterval+livePlaybackDrainTime {
		return false
	}
	return true
}

func (stream *livePlaybackStream) requestEnded() {
	stream.hasAudioPending.Store(false)
	stream.stateMutex.Lock()
	stopped := stream.stopped
	fetched := stream.fetched
	stream.stateMutex.Unlock()
	if !stopped && fetched && stream.onDisconnect != nil {
		stream.onDisconnect()
	}
}

func liveWAVHeader() []byte {
	const dataSize = uint32(0xFFFFFFFF)
	format := uint16(1)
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
		ChunkSize:     dataSize,
		Format:        [4]byte{'W', 'A', 'V', 'E'},
		Subchunk1ID:   [4]byte{'f', 'm', 't', ' '},
		Subchunk1Size: 16,
		AudioFormat:   format,
		NumChannels:   liveWAVChannels,
		SampleRate:    liveWAVSampleRate,
		ByteRate:      liveWAVSampleRate * liveWAVChannels * (liveWAVBitsPerSample / 8),
		BlockAlign:    liveWAVChannels * (liveWAVBitsPerSample / 8),
		BitsPerSample: liveWAVBitsPerSample,
		Subchunk2ID:   [4]byte{'d', 'a', 't', 'a'},
		Subchunk2Size: dataSize,
	}
	var buffer bytes.Buffer
	_ = binary.Write(&buffer, binary.LittleEndian, header)
	return buffer.Bytes()
}

// handleLiveAudio serves /live/<token>.wav. The token is taken out of the registry on
// the first fetch, so a URL is single-use and a second fetch is a 404.
func handleLiveAudio(writer http.ResponseWriter, request *http.Request) {
	file := request.PathValue("file")
	if !strings.HasSuffix(file, ".wav") {
		http.NotFound(writer, request)
		return
	}
	stream := takeLivePlaybackStream(strings.TrimSuffix(file, ".wav"))
	if stream == nil {
		http.NotFound(writer, request)
		return
	}
	if !stream.markFetched() {
		stream.requestEnded()
		http.NotFound(writer, request)
		return
	}
	defer stream.requestEnded()

	writer.Header().Set("Content-Type", "audio/wav")
	writer.Header().Set("Cache-Control", "no-store")
	flusher, _ := writer.(http.Flusher)
	if _, err := writer.Write(liveWAVHeader()); err != nil {
		return
	}
	if flusher != nil {
		flusher.Flush()
	}
	stream.serve(writer, request, flusher)
}

func (stream *livePlaybackStream) serve(writer http.ResponseWriter, request *http.Request, flusher http.Flusher) {
	bytesPerSecond := liveWAVSampleRate * liveWAVChannels * (liveWAVBitsPerSample / 8)
	bytesPerInterval := int(int64(bytesPerSecond) * int64(stream.paceInterval) / int64(time.Second))
	if bytesPerInterval < 2 {
		bytesPerInterval = 2
	}
	bytesPerInterval -= bytesPerInterval % 2
	out := make([]byte, bytesPerInterval)

	audioChannel := stream.session.audio()
	interruptions := stream.session.interrupted()
	done := stream.session.done()

	next := time.Now().Add(stream.paceInterval)
	timer := time.NewTimer(time.Until(next))
	defer timer.Stop()
	controller := http.NewResponseController(writer)

	for {
		select {
		case <-timer.C:
		case <-stream.stop:
			return
		case <-done:
			return
		case <-request.Context().Done():
			return
		}

		stream.drainInterruptions(interruptions)
		wroteAudio := stream.fillInterval(out, audioChannel)
		if stream.drainInterruptions(interruptions) {
			clear(out)
			wroteAudio = false
		}
		_ = controller.SetWriteDeadline(time.Now().Add(livePlaybackWriteTimeout))
		written, err := writer.Write(out)
		if err != nil || written != len(out) {
			return
		}
		if flusher != nil {
			flusher.Flush()
		}
		if wroteAudio {
			stream.lastAudioWrite.Store(time.Now().UnixNano())
		}

		next = nextLivePaceDeadline(next, time.Now(), stream.paceInterval)
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(time.Until(next))
	}
}

// nextLivePaceDeadline advances the wall-clock schedule by one interval. If the
// schedule has slipped by more than half an interval (a slow client or a late wakeup),
// it restarts from now instead of writing the next interval early to catch up.
func nextLivePaceDeadline(next time.Time, now time.Time, interval time.Duration) time.Time {
	if next.Add(interval / 2).Before(now) {
		return now.Add(interval)
	}
	return next.Add(interval)
}

func (stream *livePlaybackStream) drainInterruptions(interruptions <-chan struct{}) bool {
	cleared := false
	for {
		select {
		case <-interruptions:
			stream.current = nil
			stream.currentOffset = 0
			stream.hasAudioPending.Store(false)
			cleared = true
		default:
			return cleared
		}
	}
}

// fillInterval fills out with the next interval of PCM, using silence once the queued
// audio is exhausted. It consumes at most one interval from the current chunk and keeps
// the rest for later, so interruption can drop the current partially consumed chunk.
func (stream *livePlaybackStream) fillInterval(out []byte, audioChannel <-chan []byte) bool {
	clear(out)
	written := 0
	wroteAudio := false
	for written < len(out) {
		if stream.current == nil || stream.currentOffset >= len(stream.current) {
			stream.current = nil
			stream.currentOffset = 0
			select {
			case chunk, ok := <-audioChannel:
				if !ok {
					stream.hasAudioPending.Store(false)
					return wroteAudio
				}
				if len(chunk) == 0 {
					continue
				}
				stream.current = chunk
				stream.currentOffset = 0
			default:
				stream.hasAudioPending.Store(false)
				return wroteAudio
			}
		}
		copied := copy(out[written:], stream.current[stream.currentOffset:])
		written += copied
		stream.currentOffset += copied
		wroteAudio = true
		if stream.currentOffset >= len(stream.current) {
			stream.current = nil
			stream.currentOffset = 0
		}
	}
	stream.hasAudioPending.Store(stream.current != nil && stream.currentOffset < len(stream.current))
	return wroteAudio
}
