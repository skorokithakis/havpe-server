package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"testing"

	"havpe-server/api"

	"google.golang.org/protobuf/proto"
)

// TestParseVolumeCommand covers every accepted form of the volume commands, the
// normalisation applied before matching, and transcripts that must not match: other
// sentences about volume, and levels that are not plain digits.
func TestParseVolumeCommand(t *testing.T) {
	tests := []struct {
		transcript string
		want       volumeCommand
		wantLevel  float32
	}{
		{"volume up", volumeCommandUp, 0},
		{"  Volume UP  ", volumeCommandUp, 0},
		{"louder", volumeCommandUp, 0},
		{"volume down", volumeCommandDown, 0},
		{"quieter", volumeCommandDown, 0},
		{"softer.", volumeCommandDown, 0},
		{"volume 50", volumeCommandSet, 0.5},
		{"set volume to 50", volumeCommandSet, 0.5},
		{"set the volume to 50", volumeCommandSet, 0.5},
		{"set volume to 50 percent", volumeCommandSet, 0.5},
		{"set volume to 50%", volumeCommandSet, 0.5},
		{"volume 50 %", volumeCommandSet, 0.5},
		{"Volume 0!", volumeCommandSet, 0},
		{"volume 100.", volumeCommandSet, 1},
		{"volume 007", volumeCommandSet, 0.07},
		{"set volume to 050", volumeCommandSet, 0.5},
		{"set volume to 0000000000000000000000000000000000000000050", volumeCommandSet, 0.5},
		// Above 100 is a command that cannot be carried out, so it must still parse.
		{"set volume to 140", volumeCommandSet, 1.4},
		{"set volume to 99999999999999999999999999999999999999999999", volumeCommandSet, float32(math.Inf(1))},
		{"mute", volumeCommandMute, 0},
		{"Mute?", volumeCommandMute, 0},
		{"unmute", volumeCommandUnmute, 0},

		{"what is the volume of a sphere", volumeCommandNone, 0},
		{"turn the volume up a lot", volumeCommandNone, 0},
		{"set volume to fifty", volumeCommandNone, 0},
		{"set volume to 12.5", volumeCommandNone, 0},
		{"set volume to -5", volumeCommandNone, 0},
		{"set volume 50", volumeCommandNone, 0},
		{"mute the TV", volumeCommandNone, 0},
		{"", volumeCommandNone, 0},
	}
	for _, test := range tests {
		got, level := parseVolumeCommand(test.transcript)
		if got != test.want || level != test.wantLevel {
			t.Errorf("parseVolumeCommand(%q): got (%d, %v), want (%d, %v)",
				test.transcript, got, level, test.want, test.wantLevel)
		}
	}
}

// sentToDecvice decodes everything the pipeline wrote to written into the voice
// assistant events and the media player commands it sent.
func sentToDevice(t *testing.T, written *bytes.Buffer) ([]*api.VoiceAssistantEventResponse, []*api.MediaPlayerCommandRequest) {
	t.Helper()
	reader := bufio.NewReader(bytes.NewReader(written.Bytes()))
	var events []*api.VoiceAssistantEventResponse
	var commands []*api.MediaPlayerCommandRequest
	for {
		messageType, data, err := ReadFrame(reader)
		if err != nil {
			// ReadFrame wraps the end of the stream in its own error.
			if errors.Is(err, io.EOF) {
				return events, commands
			}
			t.Fatalf("ReadFrame: %v", err)
		}
		switch messageType {
		case messageTypeVoiceAssistantEventResponse:
			event := &api.VoiceAssistantEventResponse{}
			if err := proto.Unmarshal(data, event); err != nil {
				t.Fatalf("unmarshal VoiceAssistantEventResponse: %v", err)
			}
			events = append(events, event)
		case messageTypeMediaPlayerCommandRequest:
			command := &api.MediaPlayerCommandRequest{}
			if err := proto.Unmarshal(data, command); err != nil {
				t.Fatalf("unmarshal MediaPlayerCommandRequest: %v", err)
			}
			commands = append(commands, command)
		}
	}
}

// outcome summarises how a run ended: the URL the device was sent to play, whether an
// error was reported, whether it was told to keep the conversation going, and whether
// it was explicitly told to end it.
type outcome struct {
	playURL            string
	failed             bool
	continueTalk       bool
	endedConversation  bool
	mediaPlayerCommand *api.MediaPlayerCommandRequest
}

// runVolumeCommand runs one pipeline with the given transcript on connection and
// returns how it ended.
func runVolumeCommand(t *testing.T, connection *connectionState, transcript string) outcome {
	t.Helper()
	pipeline := &pipelineState{transcriptChannel: make(chan string, 1)}
	pipeline.transcriptChannel <- transcript
	written := &bytes.Buffer{}
	if err := runPipelineResponse(written, pipeline, connection, "http://tone", "http://error", "http://reply"); err != nil {
		t.Fatalf("runPipelineResponse(%q): %v", transcript, err)
	}
	events, commands := sentToDevice(t, written)
	result := outcome{}
	for _, event := range events {
		switch event.GetEventType() {
		case api.VoiceAssistantEvent_VOICE_ASSISTANT_ERROR:
			result.failed = true
		case api.VoiceAssistantEvent_VOICE_ASSISTANT_INTENT_END:
			if len(event.GetData()) == 1 && event.GetData()[0].GetValue() == "1" {
				result.continueTalk = true
			}
			if len(event.GetData()) == 1 && event.GetData()[0].GetName() == "continue_conversation" && event.GetData()[0].GetValue() == "0" {
				result.endedConversation = true
			}
		case api.VoiceAssistantEvent_VOICE_ASSISTANT_TTS_END:
			result.playURL = event.GetData()[0].GetValue()
		}
	}
	if len(commands) > 1 {
		t.Fatalf("runPipelineResponse(%q) sent %d media player commands, want at most 1", transcript, len(commands))
	}
	if len(commands) == 1 {
		result.mediaPlayerCommand = commands[0]
	}
	return result
}

// TestRunPipelineResponse_volumeCommands verifies how volume commands end a run: the
// confirmation tone and an explicit end of the conversation when carried out, the error
// sound and no command when they cannot be, and commands that build on the volume the
// previous command set before the device has reported anything.
func TestRunPipelineResponse_volumeCommands(t *testing.T) {
	const playerKey = 77

	tests := []struct {
		name       string
		connection *connectionState
		transcript string
		wantVolume float32
		wantMute   bool
		wantFailed bool
	}{
		{"device without media player", &connectionState{}, "volume up", 0, false, true},
		{"volume not known yet", &connectionState{mediaPlayerKey: playerKey}, "volume up", 0, false, true},
		{"level above 100", &connectionState{mediaPlayerKey: playerKey, mediaPlayerVolumeKnown: true, mediaPlayerVolume: 0.5}, "set volume to 140", 0, false, true},
		{"set level", &connectionState{mediaPlayerKey: playerKey}, "volume 30", 0.3, false, false},
		{"step up", &connectionState{mediaPlayerKey: playerKey, mediaPlayerVolumeKnown: true, mediaPlayerVolume: 0.5}, "volume up", 0.6, false, false},
		{"step down at the bottom", &connectionState{mediaPlayerKey: playerKey, mediaPlayerVolumeKnown: true, mediaPlayerVolume: 0.05}, "quieter", 0, false, false},
		{"mute", &connectionState{mediaPlayerKey: playerKey}, "mute", 0, true, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := runVolumeCommand(t, test.connection, test.transcript)
			if test.wantFailed {
				// A stale follow-up flag must not survive an error, so the error sound
				// must come with an explicit end of the conversation.
				if !got.failed || got.playURL != "http://error" || got.mediaPlayerCommand != nil || !got.endedConversation || got.continueTalk {
					t.Errorf("got failed=%t url=%q ended=%t continue=%t command=%v, want the error sound, an explicit end of the conversation and no command",
						got.failed, got.playURL, got.endedConversation, got.continueTalk, got.mediaPlayerCommand)
				}
				return
			}
			if got.failed || got.playURL != "http://tone" || got.continueTalk || !got.endedConversation {
				t.Errorf("got failed=%t url=%q continue=%t, want the tone and no follow-up", got.failed, got.playURL, got.continueTalk)
			}
			command := got.mediaPlayerCommand
			if command == nil || command.GetKey() != playerKey {
				t.Fatalf("no media player command for key %d sent, got %v", playerKey, command)
			}
			switch test.transcript {
			case "mute":
				if !command.GetHasCommand() || command.GetCommand() != api.MediaPlayerCommand_MEDIA_PLAYER_COMMAND_MUTE || command.GetHasVolume() {
					t.Errorf("mute command: got %v", command)
				}
			default:
				if !command.GetHasVolume() || command.GetVolume() != test.wantVolume || command.GetHasCommand() {
					t.Errorf("volume command: got %v, want volume %v", command, test.wantVolume)
				}
			}
		})
	}

	// The step is added to the stored float exactly, so the result carries whatever
	// fraction the binary float of the starting level leaves behind.
	for _, test := range []struct {
		start      float32
		transcript string
		want       float32
	}{
		{float32(0.33), "volume up", float32(0.33) + 0.1},
		{float32(0.33), "volume down", float32(0.33) - 0.1},
		{float32(0.95), "volume up", 1},
	} {
		t.Run(fmt.Sprintf("step from %v", test.start), func(t *testing.T) {
			connection := &connectionState{mediaPlayerKey: playerKey, mediaPlayerVolumeKnown: true, mediaPlayerVolume: test.start}
			got := runVolumeCommand(t, connection, test.transcript)
			if got.mediaPlayerCommand.GetVolume() != test.want {
				t.Errorf("%q from %v set %v, want %v", test.transcript, test.start, got.mediaPlayerCommand.GetVolume(), test.want)
			}
		})
	}

	t.Run("two commands compound before the device reports", func(t *testing.T) {
		connection := &connectionState{mediaPlayerKey: playerKey, mediaPlayerVolumeKnown: true, mediaPlayerVolume: 0.5}
		first := runVolumeCommand(t, connection, "volume up")
		second := runVolumeCommand(t, connection, "volume up")
		// Expected values are computed the way the server computes them, steps added to
		// the stored float without rounding: the second one is not exactly 0.7.
		secondLevel := float32(float32(0.5)+volumeStep) + volumeStep
		if first.mediaPlayerCommand.GetVolume() != float32(0.5)+volumeStep || second.mediaPlayerCommand.GetVolume() != secondLevel {
			t.Errorf("two steps up from 0.5 set %v then %v, want %v then %v",
				first.mediaPlayerCommand.GetVolume(), second.mediaPlayerCommand.GetVolume(), float32(0.5)+volumeStep, secondLevel)
		}
	})
}
