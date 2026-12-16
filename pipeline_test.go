package main

import (
	"bytes"
	"net"
	"testing"
	"time"

	"havpe-server/api"

	"google.golang.org/protobuf/proto"
)

// nullConn is a net.Conn that discards all writes and returns EOF on reads.
// It is used in tests that exercise handler logic without a real network connection.
type nullConn struct{ bytes.Buffer }

func (nullConn) Close() error                       { return nil }
func (nullConn) LocalAddr() net.Addr                { return nil }
func (nullConn) RemoteAddr() net.Addr               { return nil }
func (nullConn) SetDeadline(_ time.Time) error      { return nil }
func (nullConn) SetReadDeadline(_ time.Time) error  { return nil }
func (nullConn) SetWriteDeadline(_ time.Time) error { return nil }

// marshalAudioChunk encodes a VoiceAssistantAudio protobuf message for use as raw frame data.
func marshalAudioChunk(t *testing.T, audioData []byte) []byte {
	t.Helper()
	data, err := proto.Marshal(&api.VoiceAssistantAudio{Data: audioData})
	if err != nil {
		t.Fatalf("marshal VoiceAssistantAudio: %v", err)
	}
	return data
}

// TestHandleVoiceAssistantAudio_inactivePipelineIgnored verifies that audio frames
// arriving when no pipeline is active are silently dropped.
func TestHandleVoiceAssistantAudio_inactivePipelineIgnored(t *testing.T) {
	conn := &nullConn{}
	pipeline := &pipelineState{active: false}

	handleVoiceAssistantAudio(conn, marshalAudioChunk(t, []byte{0x01, 0x02}), pipeline, &connectionState{}, "", "", "")

	if pipeline.vadStartSent {
		t.Error("vadStartSent should remain false when pipeline is inactive")
	}
	if len(pipeline.audioBuffer) != 0 {
		t.Errorf("audioBuffer should be empty when pipeline is inactive, got %d bytes", len(pipeline.audioBuffer))
	}
}

// TestHandleVoiceAssistantAudio_accumulatesWithinWindow verifies that audio chunks are
// appended to the buffer while the capture window has not yet elapsed.
func TestHandleVoiceAssistantAudio_accumulatesWithinWindow(t *testing.T) {
	conn := &nullConn{}
	pipeline := &pipelineState{
		active:    true,
		startTime: time.Now(), // window starts now, so it has not elapsed yet
	}

	chunk := []byte{0xAA, 0xBB, 0xCC}
	handleVoiceAssistantAudio(conn, marshalAudioChunk(t, chunk), pipeline, &connectionState{}, "", "", "")

	if !pipeline.active {
		t.Error("pipeline should still be active within the capture window")
	}
	if !bytes.Equal(pipeline.audioBuffer, chunk) {
		t.Errorf("audioBuffer: got %x, want %x", pipeline.audioBuffer, chunk)
	}
	if !pipeline.vadStartSent {
		t.Error("vadStartSent should be true after the first chunk")
	}
}

// TestHandleVoiceAssistantAudio_lateFirstChunkKeepsPreSpeechWindowActive verifies that
// preSpeechTimeout is measured from the first audio chunk rather than from the start
// request. A device that plays a wake chime before streaming must not lose that time
// from the window in which the user is expected to start speaking.
func TestHandleVoiceAssistantAudio_lateFirstChunkKeepsPreSpeechWindowActive(t *testing.T) {
	conn := &nullConn{}
	pipeline := &pipelineState{
		active: true,
		// The start request arrived 4 seconds ago, longer than preSpeechTimeout, but the
		// first audio chunk only arrives now.
		startTime: time.Now().Add(-4 * time.Second),
	}

	// A partial frame avoids running the VAD, which is irrelevant to the timeout check.
	handleVoiceAssistantAudio(conn, marshalAudioChunk(t, makeZeroFrame(500)), pipeline, &connectionState{}, "", "", "")

	if !pipeline.active {
		t.Error("pipeline should stay active: pre-speech timeout is measured from the first audio chunk")
	}
	if !pipeline.vadStartSent {
		t.Error("vadStartSent should be true after the first chunk")
	}
}

// TestHandleVoiceAssistantAudio_windowElapsedFinalises verifies that once
// audioCaptureWindow has elapsed the pipeline is deactivated and the response is sent.
// We back-date startTime so the window appears to have already elapsed.
func TestHandleVoiceAssistantAudio_windowElapsedFinalises(t *testing.T) {
	conn := &nullConn{}
	pipeline := &pipelineState{
		active:    true,
		startTime: time.Now().Add(-(audioCaptureWindow + time.Millisecond)),
	}

	chunk := []byte{0x01, 0x02}
	handleVoiceAssistantAudio(conn, marshalAudioChunk(t, chunk), pipeline, &connectionState{}, "", "", "")

	if pipeline.active {
		t.Error("pipeline should be inactive after the capture window elapses")
	}
}

// TestHandleVoiceAssistantAudio_stragglersIgnoredAfterFinalise verifies that audio
// frames arriving after the pipeline has been finalised are silently dropped.
func TestHandleVoiceAssistantAudio_stragglersIgnoredAfterFinalise(t *testing.T) {
	conn := &nullConn{}
	// Simulate a pipeline that was already finalised.
	pipeline := &pipelineState{active: false}

	handleVoiceAssistantAudio(conn, marshalAudioChunk(t, []byte{0xFF}), pipeline, &connectionState{}, "", "", "")

	if len(pipeline.audioBuffer) != 0 {
		t.Errorf("straggler audio should not be buffered, got %d bytes", len(pipeline.audioBuffer))
	}
}

// TestHandleVoiceAssistantRequest_startTrue verifies that a start=true request
// initialises the pipeline state correctly and that the per-run reset keeps the
// connection's detector, since the detector would otherwise be lost after the first run.
func TestHandleVoiceAssistantRequest_startTrue(t *testing.T) {
	conn := &nullConn{}
	detector := newTestDetector(t)
	pipeline := &pipelineState{}
	connection := &connectionState{detector: detector}

	requestData, err := proto.Marshal(&api.VoiceAssistantRequest{Start: true})
	if err != nil {
		t.Fatalf("marshal VoiceAssistantRequest: %v", err)
	}

	before := time.Now()
	handleVoiceAssistantRequest(conn, requestData, pipeline, connection)
	after := time.Now()

	if !pipeline.active {
		t.Error("pipeline should be active after start=true")
	}
	if pipeline.startTime.Before(before) || pipeline.startTime.After(after) {
		t.Errorf("startTime %v not in expected range [%v, %v]", pipeline.startTime, before, after)
	}
	if connection.detector != detector {
		t.Error("the connection's VAD detector should survive the start of a run")
	}
}

// TestHandleVoiceAssistantRequest_startFalse verifies that a start=false request
// resets the pipeline state without dropping the state that belongs to the connection
// rather than to the cancelled run.
func TestHandleVoiceAssistantRequest_startFalse(t *testing.T) {
	conn := &nullConn{}
	detector := newTestDetector(t)
	pipeline := &pipelineState{
		active:       true,
		vadStartSent: true,
		audioBuffer:  []byte{0x01},
	}
	connection := &connectionState{
		detector:   detector,
		deviceName: "kitchen",
		history:    []chatMessage{{Role: "user", Content: "earlier turn"}},
	}

	requestData, err := proto.Marshal(&api.VoiceAssistantRequest{Start: false})
	if err != nil {
		t.Fatalf("marshal VoiceAssistantRequest: %v", err)
	}

	handleVoiceAssistantRequest(conn, requestData, pipeline, connection)

	if pipeline.active {
		t.Error("pipeline should be inactive after start=false")
	}
	if len(pipeline.audioBuffer) != 0 {
		t.Errorf("audioBuffer should be cleared after start=false, got %d bytes", len(pipeline.audioBuffer))
	}
	if connection.detector != detector || connection.deviceName != "kitchen" {
		t.Errorf("the detector and device name should survive the reset, got detector=%v deviceName=%q",
			connection.detector, connection.deviceName)
	}
	if len(connection.history) != 1 || connection.history[0].Content != "earlier turn" {
		t.Errorf("history should survive a device-side cancel, got %v", connection.history)
	}
}

// TestHandleVoiceAssistantAudio_preSpeechTimeoutKeepsHistory verifies that an aborted
// follow-up turn leaves the conversation history alone.
func TestHandleVoiceAssistantAudio_preSpeechTimeoutKeepsHistory(t *testing.T) {
	conn := &nullConn{}
	pipeline := &pipelineState{
		active:         true,
		startTime:      time.Now(),
		vadStartSent:   true,
		firstAudioTime: time.Now().Add(-(preSpeechTimeout + time.Millisecond)),
	}
	connection := &connectionState{
		history: []chatMessage{{Role: "user", Content: "earlier turn"}},
	}

	// A partial frame avoids running the VAD, which is irrelevant to the timeout check.
	handleVoiceAssistantAudio(conn, marshalAudioChunk(t, makeZeroFrame(500)), pipeline, connection, "", "", "")

	if len(connection.history) != 1 || connection.history[0].Content != "earlier turn" {
		t.Errorf("history should survive the pre-speech timeout, got %v", connection.history)
	}
}

// TestEndTurnIfNoAudio_endsIdleTurnAfterTimeout verifies that a run which never receives
// audio is ended with RUN_END once noAudioTimeout has passed, that its pipeline state is
// reset, and that a late first audio chunk afterwards is ignored as inactive audio.
func TestEndTurnIfNoAudio_endsIdleTurnAfterTimeout(t *testing.T) {
	var written bytes.Buffer
	pipeline := &pipelineState{
		active:            true,
		startTime:         time.Now().Add(-(noAudioTimeout + time.Millisecond)),
		transcriptChannel: make(chan string, 1),
	}

	if err := endTurnIfNoAudio(&written, pipeline); err != nil {
		t.Fatalf("endTurnIfNoAudio: %v", err)
	}
	if pipeline.active || pipeline.vadStartSent || pipeline.transcriptChannel != nil {
		t.Errorf("pipeline should be reset after the no-audio timeout, got %+v", pipeline)
	}
	events := sentEvents(t, &written)
	if len(events) != 1 || events[0].GetEventType() != api.VoiceAssistantEvent_VOICE_ASSISTANT_RUN_END {
		t.Fatalf("expected only RUN_END, got %v", events)
	}

	// A first audio chunk arriving after the timeout must be dropped rather than reviving
	// the run, because the check runs before each message is dispatched.
	if err := handleVoiceAssistantAudio(&written, marshalAudioChunk(t, []byte{0x01, 0x02}), pipeline, &connectionState{}, "", "", ""); err != nil {
		t.Fatalf("handleVoiceAssistantAudio: %v", err)
	}
	if pipeline.active || pipeline.vadStartSent || len(pipeline.audioBuffer) != 0 {
		t.Error("late audio chunk should be ignored after the no-audio timeout")
	}
}

// TestEndTurnIfNoAudio_waitsForTimeoutAndAudio verifies that the check leaves the pipeline
// alone before noAudioTimeout has passed and once any audio has arrived, including in
// recording mode where firstAudioTime is never set and only vadStartSent marks audio.
func TestEndTurnIfNoAudio_waitsForTimeoutAndAudio(t *testing.T) {
	var written bytes.Buffer

	pending := &pipelineState{active: true, startTime: time.Now()}
	if err := endTurnIfNoAudio(&written, pending); err != nil {
		t.Fatalf("endTurnIfNoAudio: %v", err)
	}
	if !pending.active {
		t.Error("pipeline should stay active before noAudioTimeout has passed")
	}

	recording := &pipelineState{
		active:       true,
		startTime:    time.Now().Add(-(noAudioTimeout + time.Millisecond)),
		vadStartSent: true,
	}
	if err := endTurnIfNoAudio(&written, recording); err != nil {
		t.Fatalf("endTurnIfNoAudio: %v", err)
	}
	if !recording.active {
		t.Error("pipeline should stay active once audio has arrived")
	}

	if events := sentEvents(t, &written); len(events) != 0 {
		t.Errorf("no events should be sent, got %v", events)
	}
}

// makeZeroFrame returns a slice of n zero bytes, representing silence in 16-bit LE PCM.
func makeZeroFrame(n int) []byte {
	return make([]byte, n)
}

// TestHandleVoiceAssistantAudio_vadFrameBufferingCarriesRemainder verifies that bytes
// that don't fill a complete 1024-byte VAD window are held in vadFrameBuffer and not lost.
func TestHandleVoiceAssistantAudio_vadFrameBufferingCarriesRemainder(t *testing.T) {
	conn := &nullConn{}
	pipeline := &pipelineState{
		active:    true,
		startTime: time.Now(),
	}

	// Send 500 bytes — less than one full VAD window (1024 bytes).
	chunk := makeZeroFrame(500)
	handleVoiceAssistantAudio(conn, marshalAudioChunk(t, chunk), pipeline, &connectionState{}, "", "", "")

	if !pipeline.active {
		t.Error("pipeline should still be active: no full VAD window processed yet")
	}
	if len(pipeline.vadFrameBuffer) != 500 {
		t.Errorf("vadFrameBuffer: got %d bytes, want 500", len(pipeline.vadFrameBuffer))
	}
}

// TestHandleVoiceAssistantAudio_silenceBeforeSpeechDoesNotFinalise verifies that
// consecutive silence frames do not trigger end-of-speech before any speech is detected.
func TestHandleVoiceAssistantAudio_silenceBeforeSpeechDoesNotFinalise(t *testing.T) {
	conn := &nullConn{}
	pipeline := &pipelineState{
		active:    true,
		startTime: time.Now(),
	}
	connection := &connectionState{detector: newTestDetector(t)}

	// Send enough silence to trigger more than silenceFramesRequired Detect calls, but
	// no speech first. Each Detect call consumes vadFrameSize bytes.
	silenceData := makeZeroFrame(vadFrameSize * (silenceFramesRequired + 5))
	handleVoiceAssistantAudio(conn, marshalAudioChunk(t, silenceData), pipeline, connection, "", "", "")

	if !pipeline.active {
		t.Error("pipeline should not be finalised by silence before any speech is detected")
	}
	if pipeline.consecutiveSilenceFrames != 0 {
		t.Errorf("consecutiveSilenceFrames should be 0 before speech detected, got %d",
			pipeline.consecutiveSilenceFrames)
	}
}

// TestHandleVoiceAssistantAudio_vadEndOfSpeechFinalises verifies that the pipeline is
// finalized when silenceFramesRequired consecutive silence frames follow detected speech.
// We manipulate the pipeline state directly to simulate prior speech detection, then
// send enough silence to cross the threshold.
func TestHandleVoiceAssistantAudio_vadEndOfSpeechFinalises(t *testing.T) {
	conn := &nullConn{}
	pipeline := &pipelineState{
		active:         true,
		startTime:      time.Now(),
		vadStartSent:   true,
		speechDetected: true,
		// Already at silenceFramesRequired-1 so one more Detect call tips it over.
		consecutiveSilenceFrames: silenceFramesRequired - 1,
	}
	connection := &connectionState{detector: newTestDetector(t)}

	// One complete VAD frame (vadFrameSize) of silence should push
	// consecutiveSilenceFrames to the threshold and finalise the pipeline.
	silenceData := makeZeroFrame(vadFrameSize)
	handleVoiceAssistantAudio(conn, marshalAudioChunk(t, silenceData), pipeline, connection, "", "", "")

	if pipeline.active {
		t.Error("pipeline should be finalised after reaching the silence threshold")
	}
}

// TestBuildWAV verifies that buildWAV produces a correctly-structured RIFF/WAVE file.
// The WAV header fields are checked against the expected values for 16kHz mono 16-bit PCM.
func TestBuildWAV(t *testing.T) {
	pcm := make([]byte, 3200) // 100ms of silence at 16kHz 16-bit mono
	for i := range pcm {
		pcm[i] = byte(i % 256)
	}

	wav := buildWAV(pcm)

	// Minimum WAV file is 44-byte header + PCM data.
	if len(wav) != 44+len(pcm) {
		t.Fatalf("WAV length: got %d, want %d", len(wav), 44+len(pcm))
	}

	// RIFF chunk ID.
	if string(wav[0:4]) != "RIFF" {
		t.Errorf("ChunkID: got %q, want %q", wav[0:4], "RIFF")
	}
	// WAVE format marker.
	if string(wav[8:12]) != "WAVE" {
		t.Errorf("Format: got %q, want %q", wav[8:12], "WAVE")
	}
	// fmt subchunk ID.
	if string(wav[12:16]) != "fmt " {
		t.Errorf("Subchunk1ID: got %q, want %q", wav[12:16], "fmt ")
	}
	// data subchunk ID.
	if string(wav[36:40]) != "data" {
		t.Errorf("Subchunk2ID: got %q, want %q", wav[36:40], "data")
	}

	// PCM data must be appended verbatim after the 44-byte header.
	if !bytes.Equal(wav[44:], pcm) {
		t.Error("PCM data in WAV does not match input")
	}
}

// TestHandleRecordingAudio_interUtteranceSilenceTimeout verifies that the session ends
// when no speech is detected within interUtteranceSilenceTimeout of the session start.
// lastSpeechEndTime is zero so startTime is used as the reference for the timeout.
func TestHandleRecordingAudio_interUtteranceSilenceTimeout(t *testing.T) {
	// Point recordDir at a temp directory so the WAV write on session end succeeds.
	tmpDir := t.TempDir()
	origRecordDir := recordDir
	recordDir = tmpDir
	defer func() { recordDir = origRecordDir }()

	conn := &nullConn{}
	pipeline := &pipelineState{
		active:    true,
		startTime: time.Now().Add(-(interUtteranceSilenceTimeout + time.Millisecond)),
	}
	connection := &connectionState{}

	// Send a small silent chunk — not enough to trigger VAD speech detection.
	chunk := makeZeroFrame(32)
	handleRecordingAudio(conn, marshalAudioChunk(t, chunk), pipeline, connection)

	if pipeline.active {
		t.Error("pipeline should be inactive after inter-utterance silence timeout")
	}
}

// TestHandleRecordingAudio_inactivePipelineIgnoredByParent verifies that the parent
// handleVoiceAssistantAudio drops audio when the pipeline is inactive, even in recording mode.
func TestHandleRecordingAudio_inactivePipelineIgnoredByParent(t *testing.T) {
	origRecordDir := recordDir
	recordDir = "/tmp"
	defer func() { recordDir = origRecordDir }()

	conn := &nullConn{}
	pipeline := &pipelineState{active: false}

	handleVoiceAssistantAudio(conn, marshalAudioChunk(t, []byte{0x01, 0x02}), pipeline, &connectionState{}, "", "", "")

	if len(pipeline.audioBuffer) != 0 {
		t.Errorf("audioBuffer should be empty when pipeline is inactive, got %d bytes", len(pipeline.audioBuffer))
	}
}

// TestHandleVoiceAssistantRequest_decodeErrorStopsWorker verifies that a malformed
// request stops and clears any worker from the previous run, instead of resetting the
// struct and leaving the socket and goroutines alive.
func TestHandleVoiceAssistantRequest_decodeErrorStopsWorker(t *testing.T) {
	conn := &nullConn{}
	stopped := false
	pipeline := &pipelineState{
		active:    true,
		sttWorker: &sttWorker{cancel: func() { stopped = true }},
	}

	// 0x08 is a field-1 varint tag with no value, which cannot be a valid request.
	handleVoiceAssistantRequest(conn, []byte{0x08}, pipeline, &connectionState{})

	if !stopped {
		t.Error("the previous run's STT worker was not stopped")
	}
	if pipeline.sttWorker != nil {
		t.Error("sttWorker should be cleared after a malformed request")
	}
	if pipeline.active {
		t.Error("pipeline should be reset after a malformed request")
	}
}
