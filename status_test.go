package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func requestStatusPage(t *testing.T, password string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	if password != "" {
		request.SetBasicAuth("", password)
	}
	recorder := httptest.NewRecorder()
	handleStatus(recorder, request)
	return recorder
}

func TestStatusPageRequiresAuth(t *testing.T) {
	previousPassword := apiPassword
	apiPassword = "status-password"
	t.Cleanup(func() { apiPassword = previousPassword })

	unauthorized := requestStatusPage(t, "")
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("GET / without credentials should return 401, got %d", unauthorized.Code)
	}
	if unauthorized.Header().Get("WWW-Authenticate") == "" {
		t.Fatal("401 response should include a WWW-Authenticate header")
	}
	if strings.Contains(unauthorized.Body.String(), "havpe-server") {
		t.Fatal("unauthorized response must not contain dashboard content")
	}

	wrongPassword := requestStatusPage(t, "not-the-password")
	if wrongPassword.Code != http.StatusUnauthorized {
		t.Fatalf("GET / with a wrong password should return 401, got %d", wrongPassword.Code)
	}

	authorized := requestStatusPage(t, "status-password")
	if authorized.Code != http.StatusOK {
		t.Fatalf("GET / with the password should return 200, got %d", authorized.Code)
	}
	if contentType := authorized.Header().Get("Content-Type"); !strings.HasPrefix(contentType, "text/html") {
		t.Fatalf("GET / should return HTML, got Content-Type %q", contentType)
	}
	body := authorized.Body.String()
	for _, expected := range []string{`<h1>havpe-server</h1>`, `<meta http-equiv="refresh" content="10">`} {
		if !strings.Contains(body, expected) {
			t.Fatalf("GET / body should contain %q", expected)
		}
	}

	otherPath := httptest.NewRequest(http.MethodGet, "/does-not-exist", nil)
	otherPath.SetBasicAuth("", "status-password")
	otherRecorder := httptest.NewRecorder()
	handleStatus(otherRecorder, otherPath)
	if otherRecorder.Code != http.StatusNotFound {
		t.Fatalf("GET on another path should return 404, got %d", otherRecorder.Code)
	}
}

func TestStatusPageNeverRendersSecrets(t *testing.T) {
	previousPassword := apiPassword
	previousSonioxKey := sonioxAPIKey
	previousHomeCommandURL := homeCommandURL
	previousBackends := activeBackends
	previousShortcutsFilePath := shortcutsFilePath
	previousRecordDir := recordDir
	previousSonioxAPIKeySet := statusSonioxAPIKeySet
	previousHomeCommandURLSet := statusHomeCommandURLSet
	previousRegion := statusSonioxRegion
	previousVoice := statusSonioxVoice
	statusDevicesMutex.Lock()
	previousDevices := statusDevices
	statusDevices = map[string]*statusDeviceRecord{}
	statusDevicesMutex.Unlock()
	t.Cleanup(func() {
		apiPassword = previousPassword
		sonioxAPIKey = previousSonioxKey
		homeCommandURL = previousHomeCommandURL
		activeBackends = previousBackends
		shortcutsFilePath = previousShortcutsFilePath
		recordDir = previousRecordDir
		statusSonioxAPIKeySet = previousSonioxAPIKeySet
		statusHomeCommandURLSet = previousHomeCommandURLSet
		statusSonioxRegion = previousRegion
		statusSonioxVoice = previousVoice
		statusDevicesMutex.Lock()
		statusDevices = previousDevices
		statusDevicesMutex.Unlock()
	})

	apiPassword = "status-page-password"
	sonioxAPIKey = "soniox-secret-value"
	homeCommandURL = "https://home.example/secret-command-token"
	statusSonioxAPIKeySet = true
	statusHomeCommandURLSet = true
	statusSonioxRegion = "eu"
	statusSonioxVoice = "Sebastian"
	shortcutsFilePath = ""
	recordDir = ""

	openaiBackend := &chatBackend{
		Name:      "openai",
		BaseURL:   "https://api.example",
		APIKey:    "openai-secret-value",
		APIKeyEnv: "OPENAI_API_KEY",
		Model:     "gpt-6-luna",
		Tools:     true,
	}
	fileKeyBackend := &chatBackend{
		Name:    "stavrobot",
		BaseURL: "https://stavrobot.example",
		APIKey:  "file-secret-value",
		Model:   "stavrobot",
	}
	liveBackend := &chatBackend{
		Name:      "gemini-live",
		APIKey:    "gemini-secret-value",
		APIKeyEnv: "GEMINI_API_KEY",
		Model:     "gemini-live-3",
		Live:      true,
	}
	activeBackends = &backendsConfig{
		Default: openaiBackend,
		Devices: map[string]*chatBackend{
			"kitchen":     fileKeyBackend,
			"living-room": openaiBackend,
			"office":      liveBackend,
		},
		Backends: map[string]*chatBackend{
			"openai":      openaiBackend,
			"stavrobot":   fileKeyBackend,
			"gemini-live": liveBackend,
		},
	}

	response := requestStatusPage(t, "status-page-password")
	if response.Code != http.StatusOK {
		t.Fatalf("GET / should return 200, got %d", response.Code)
	}
	body := response.Body.String()

	for _, expected := range []string{
		"Set (<code>SONIOX_API_KEY</code>)",
		"Set (<code>HOME_COMMAND_URL</code>)",
		"Set (<code>OPENAI_API_KEY</code>)",
		"Set (<code>GEMINI_API_KEY</code>)",
		"Set (in backends file)",
		"No devices found yet.",
	} {
		if !strings.Contains(body, expected) {
			t.Fatalf("status page should contain %q", expected)
		}
	}
	for _, secret := range []string{
		"status-page-password",
		"soniox-secret-value",
		"home.example/secret-command-token",
		"openai-secret-value",
		"file-secret-value",
		"gemini-secret-value",
	} {
		if strings.Contains(body, secret) {
			t.Fatalf("status page must never render secret %q", secret)
		}
	}
}
