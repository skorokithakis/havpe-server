package main

import "testing"

// TestResolveProviderConfig covers the startup validation that replaces the old
// unconditional ElevenLabs key check. A default environment must keep working, a key must
// only be required for a provider that is actually selected, and both the provider value
// and the region must be rejected rather than silently defaulted.
func TestResolveProviderConfig(t *testing.T) {
	tests := []struct {
		name             string
		sttProvider      string
		ttsProvider      string
		elevenLabsAPIKey string
		sonioxAPIKey     string
		sonioxRegion     string
		wantErr          bool
		wantSTTProvider  string
		wantTTSProvider  string
		wantSTTEndpoint  string
		wantTTSEndpoint  string
	}{
		{
			name:             "defaults to elevenlabs",
			elevenLabsAPIKey: "elevenlabs-key",
			wantSTTProvider:  providerElevenLabs,
			wantTTSProvider:  providerElevenLabs,
			wantSTTEndpoint:  "wss://stt-rt.soniox.com/transcribe-websocket",
			wantTTSEndpoint:  "https://tts-rt.soniox.com/tts",
		},
		{
			name:            "both soniox needs no elevenlabs key",
			sttProvider:     providerSoniox,
			ttsProvider:     providerSoniox,
			sonioxAPIKey:    "soniox-key",
			wantSTTProvider: providerSoniox,
			wantTTSProvider: providerSoniox,
			wantSTTEndpoint: "wss://stt-rt.soniox.com/transcribe-websocket",
			wantTTSEndpoint: "https://tts-rt.soniox.com/tts",
		},
		{
			name:            "eu region selects eu hosts",
			sttProvider:     providerSoniox,
			ttsProvider:     providerSoniox,
			sonioxAPIKey:    "soniox-key",
			sonioxRegion:    "eu",
			wantSTTProvider: providerSoniox,
			wantTTSProvider: providerSoniox,
			wantSTTEndpoint: "wss://stt-rt.eu.soniox.com/transcribe-websocket",
			wantTTSEndpoint: "https://tts-rt.eu.soniox.com/tts",
		},
		{
			name:             "mixed providers default region",
			sttProvider:      providerSoniox,
			ttsProvider:      providerElevenLabs,
			elevenLabsAPIKey: "elevenlabs-key",
			sonioxAPIKey:     "soniox-key",
			wantSTTProvider:  providerSoniox,
			wantTTSProvider:  providerElevenLabs,
			wantSTTEndpoint:  "wss://stt-rt.soniox.com/transcribe-websocket",
			wantTTSEndpoint:  "https://tts-rt.soniox.com/tts",
		},
		{
			name:             "soniox without key",
			sttProvider:      providerSoniox,
			elevenLabsAPIKey: "elevenlabs-key",
			wantErr:          true,
		},
		{
			name:         "elevenlabs without key",
			sonioxAPIKey: "soniox-key",
			wantErr:      true,
		},
		{
			name:             "unknown stt provider",
			sttProvider:      "whisper",
			elevenLabsAPIKey: "elevenlabs-key",
			wantErr:          true,
		},
		{
			name:             "unknown tts provider",
			ttsProvider:      "whisper",
			elevenLabsAPIKey: "elevenlabs-key",
			wantErr:          true,
		},
		{
			name:             "unknown region",
			elevenLabsAPIKey: "elevenlabs-key",
			sonioxRegion:     "mars",
			wantErr:          true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			config, err := resolveProviderConfig(
				test.sttProvider,
				test.ttsProvider,
				test.elevenLabsAPIKey,
				test.sonioxAPIKey,
				test.sonioxRegion,
				"",
			)
			if test.wantErr {
				if err == nil {
					t.Fatalf("expected an error, got config %+v", config)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveProviderConfig: %v", err)
			}
			if config.sttProvider != test.wantSTTProvider {
				t.Errorf("sttProvider: got %q, want %q", config.sttProvider, test.wantSTTProvider)
			}
			if config.ttsProvider != test.wantTTSProvider {
				t.Errorf("ttsProvider: got %q, want %q", config.ttsProvider, test.wantTTSProvider)
			}
			if config.sonioxSTTEndpoint != test.wantSTTEndpoint {
				t.Errorf("sonioxSTTEndpoint: got %q, want %q", config.sonioxSTTEndpoint, test.wantSTTEndpoint)
			}
			if config.sonioxTTSEndpoint != test.wantTTSEndpoint {
				t.Errorf("sonioxTTSEndpoint: got %q, want %q", config.sonioxTTSEndpoint, test.wantTTSEndpoint)
			}
		})
	}
}
