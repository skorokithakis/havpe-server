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

func serviceRow(t *testing.T, body string, name string) string {
	t.Helper()
	rowStart := strings.Index(body, "<tr><td>"+name+"</td>")
	if rowStart < 0 {
		t.Fatalf("status page is missing service row %q", name)
	}
	rowEnd := strings.Index(body[rowStart:], "</tr>")
	if rowEnd < 0 {
		t.Fatalf("status page row %q is not closed", name)
	}
	return body[rowStart : rowStart+rowEnd+len("</tr>")]
}

func TestStatusPageLiveToolRows(t *testing.T) {
	previousPassword := apiPassword
	previousBackends := activeBackends
	t.Cleanup(func() {
		apiPassword = previousPassword
		activeBackends = previousBackends
	})
	apiPassword = "live-tools-password"

	t.Run("on for live backends with tools", func(t *testing.T) {
		t.Setenv("SYMPHONY_BASE_URL", "https://symphony.example/base")
		t.Setenv("SYMPHONY_API_TOKEN", "symphony-status-secret")
		t.Setenv("ANTHROPIC_API_KEY", "anthropic-status-secret")
		t.Setenv("ANTHROPIC_MODEL", "claude-opus-5-5-status")
		t.Setenv("ANTHROPIC_BASE_URL", "https://anthropic.example")
		t.Setenv("TZ", "Europe/Athens")
		alpha := &chatBackend{Name: "alpha-live", Live: true, Tools: true}
		zeta := &chatBackend{Name: "zeta-live", Live: true, Tools: true}
		liveNoTools := &chatBackend{Name: "mid-live", Live: true, Tools: false}
		chatTools := &chatBackend{Name: "chat-tools", Tools: true}
		activeBackends = &backendsConfig{
			Default: chatTools,
			Backends: map[string]*chatBackend{
				"alpha-live": alpha,
				"mid-live":   liveNoTools,
				"chat-tools": chatTools,
				"zeta-live":  zeta,
			},
		}

		body := requestStatusPage(t, "live-tools-password").Body.String()
		symphonyRow := serviceRow(t, body, "Symphony tools")
		for _, expected := range []string{
			"<td>On</td>",
			"Set (<code>SYMPHONY_API_TOKEN</code>)",
			"Base URL <code>https://symphony.example/base</code>",
			"Used by backends alpha-live, zeta-live",
		} {
			if !strings.Contains(symphonyRow, expected) {
				t.Errorf("Symphony row missing %q: %s", expected, symphonyRow)
			}
		}
		for _, forbidden := range []string{"mid-live", "chat-tools"} {
			if strings.Contains(symphonyRow, forbidden) {
				t.Errorf("Symphony row includes non-Live-tools backend %q: %s", forbidden, symphonyRow)
			}
		}

		claudeRow := serviceRow(t, body, "Claude (ask_claude)")
		for _, expected := range []string{
			"<td>On</td>",
			"Set (<code>ANTHROPIC_API_KEY</code>)",
			"Model <code>claude-opus-5-5-status</code>",
			"Base URL <code>https://anthropic.example</code>",
			"Used by backends alpha-live, zeta-live",
		} {
			if !strings.Contains(claudeRow, expected) {
				t.Errorf("Claude row missing %q: %s", expected, claudeRow)
			}
		}

		clockRow := serviceRow(t, body, "Clock (get_current_time)")
		for _, expected := range []string{
			"<td>On</td>",
			"<td>n/a</td>",
			"Time zone <code>Europe/Athens</code>",
		} {
			if !strings.Contains(clockRow, expected) {
				t.Errorf("Clock row missing %q: %s", expected, clockRow)
			}
		}

		for _, secret := range []string{"symphony-status-secret", "anthropic-status-secret"} {
			if strings.Contains(body, secret) {
				t.Errorf("status page rendered secret %q", secret)
			}
		}
	})

	t.Run("off without a live tools backend", func(t *testing.T) {
		t.Setenv("SYMPHONY_BASE_URL", "https://symphony.example/base")
		t.Setenv("SYMPHONY_API_TOKEN", "symphony-status-secret")
		t.Setenv("ANTHROPIC_API_KEY", "anthropic-status-secret")
		chatTools := &chatBackend{Name: "chat-tools", Tools: true}
		liveNoTools := &chatBackend{Name: "mid-live", Live: true, Tools: false}
		activeBackends = &backendsConfig{
			Default: chatTools,
			Backends: map[string]*chatBackend{
				"chat-tools": chatTools,
				"mid-live":   liveNoTools,
			},
		}

		body := requestStatusPage(t, "live-tools-password").Body.String()
		for _, name := range []string{"Symphony tools", "Claude (ask_claude)", "Clock (get_current_time)"} {
			row := serviceRow(t, body, name)
			if !strings.Contains(row, `<td class="off">Off</td>`) {
				t.Errorf("%s row should be Off: %s", name, row)
			}
		}
		if strings.Contains(serviceRow(t, body, "Symphony tools"), "Used by backend") {
			t.Error("Symphony row should not list any backend when none is Live with tools")
		}
	})

	t.Run("partial Symphony configuration and Claude defaults", func(t *testing.T) {
		t.Setenv("SYMPHONY_BASE_URL", "https://symphony.example/base")
		t.Setenv("SYMPHONY_API_TOKEN", "")
		t.Setenv("ANTHROPIC_API_KEY", "")
		t.Setenv("ANTHROPIC_MODEL", "")
		t.Setenv("ANTHROPIC_BASE_URL", "")
		t.Setenv("TZ", "UTC")
		liveTools := &chatBackend{Name: "gemini-live", Live: true, Tools: true}
		activeBackends = &backendsConfig{
			Default:  liveTools,
			Backends: map[string]*chatBackend{"gemini-live": liveTools},
		}

		body := requestStatusPage(t, "live-tools-password").Body.String()
		symphonyRow := serviceRow(t, body, "Symphony tools")
		if !strings.Contains(symphonyRow, `<td class="off">Off</td>`) || !strings.Contains(symphonyRow, "<td>Not set</td>") ||
			!strings.Contains(symphonyRow, "Base URL <code>https://symphony.example/base</code>") {
			t.Errorf("Symphony row with only base URL: %s", symphonyRow)
		}
		claudeRow := serviceRow(t, body, "Claude (ask_claude)")
		if !strings.Contains(claudeRow, `<td class="off">Off</td>`) || !strings.Contains(claudeRow, "<td>Not set</td>") ||
			!strings.Contains(claudeRow, "Model <code>claude-opus-5-5</code>") ||
			!strings.Contains(claudeRow, "Base URL <code>https://api.anthropic.com</code>") {
			t.Errorf("Claude row with defaults: %s", claudeRow)
		}
		clockRow := serviceRow(t, body, "Clock (get_current_time)")
		if !strings.Contains(clockRow, "<td>On</td>") || !strings.Contains(clockRow, "Time zone <code>UTC</code>") {
			t.Errorf("Clock row should be on for a Live tools backend: %s", clockRow)
		}
	})
}
