package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
)

func shortcutToolCall(name string, arguments string) chatToolCall {
	call := chatToolCall{ID: "call_1", Type: "function"}
	call.Function.Name = name
	call.Function.Arguments = arguments
	return call
}

func setupShortcutsFile(t *testing.T, content string) string {
	t.Helper()
	loadTestCatalogue(t)
	originalPath, originalURL, originalShortcuts := shortcutsFilePath, homeCommandURL, shortcuts
	t.Cleanup(func() {
		shortcutsFilePath, homeCommandURL, shortcuts = originalPath, originalURL, originalShortcuts
	})
	path := filepath.Join(t.TempDir(), "shortcuts.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write shortcuts file: %v", err)
	}
	shortcutsFilePath = path
	shortcuts = nil
	return path
}

// TestHomeShortcutCommand verifies that home shortcuts are recognised from parsed URLs,
// not string prefixes, and only when the single command parameter is present.
func TestHomeShortcutCommand(t *testing.T) {
	originalURL := homeCommandURL
	t.Cleanup(func() { homeCommandURL = originalURL })
	homeCommandURL = "https://gweet.example/hook?token=secret"

	tests := []struct {
		name        string
		url         string
		wantCommand string
		want        bool
	}{
		{
			name:        "exact home shortcut",
			url:         "https://gweet.example/hook?token=secret&command=kitchen+lights+off",
			wantCommand: "kitchen lights off",
			want:        true,
		},
		{
			name:        "query order does not matter",
			url:         "https://gweet.example/hook?command=kitchen+lights+off&token=secret",
			wantCommand: "kitchen lights off",
			want:        true,
		},
		{
			name: "extra query parameter",
			url:  "https://gweet.example/hook?token=secret&command=kitchen+lights+off&extra=1",
		},
		{
			name: "path prefix is not enough",
			url:  "https://gweet.example/hook-evil?token=secret&command=kitchen+lights+off",
		},
		{
			name: "duplicate command parameter",
			url:  "https://gweet.example/hook?token=secret&command=auto+on&command=auto+off",
		},
		{
			name: "missing base query parameter",
			url:  "https://gweet.example/hook?command=kitchen+lights+off",
		},
		{
			name: "no command parameter",
			url:  "https://gweet.example/hook?token=secret",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			command, ok := homeShortcutCommand(test.url)
			if ok != test.want || command != test.wantCommand {
				t.Errorf("homeShortcutCommand(%q): got (%q, %t), want (%q, %t)",
					test.url, command, ok, test.wantCommand, test.want)
			}
		})
	}
}

func TestValidateHomeCommandCatalogueForms(t *testing.T) {
	loadTestCatalogue(t)

	accepted := []string{
		"kitchen light on",
		"kitchen lights off",
		"middle bathroom lights on",
		"all lights off",
		"living room light on",
		"living room lights off",
		"living room ceiling on",
		"livingroom light on",
		"livingroom lights off",
		"living room lamp on",
		"livingroom lamp off",
		"office light brightness 50",
		"office lights brightness 05",
		"middlebathroom lights brightness ٠٥٠",
		"livingroom lights brightness 50",
		"living room ceiling brightness 100",
		"middle bathroom light color FF0000",
		"office lights color 00ff00",
		"livingroom lights color 0.3,0.3 FF0000 0,254,254",
		"living room ceiling color FF0000",
		"christmas tree on",
		"tv off",
		"livingroom tv on",
		"printer on",
		"vacuum start",
		"vacuum dock",
		"vacuum on",
		"vacuum off",
		"computer wake",
		"start zeus",
		"automation on",
		"office automation off",
		"livingroom automation on",
		"auto on",
		"auto livingroom off",
		"auto middlebathroom on",
		"building door open",
	}
	for _, command := range accepted {
		if err := validateHomeCommand(command); err != nil {
			t.Errorf("validateHomeCommand(%q): %v", command, err)
		}
	}

	rejected := []string{
		"printer off",
		"bedroom projector on",
		"living room light brightness 50",
		"living room lights color FF0000",
		"living room tv on",
		"vacuum stop",
		"living room lamp brightness 50",
		"auto kitchen off",
		"auto all off",
		"auto on office",
		"exit everything",
		"goodnight",
		"cat feeder open",
		"kitchen light on\n",
		"office lights brightness 999",
	}
	for _, command := range rejected {
		if err := validateHomeCommand(command); err == nil {
			t.Errorf("validateHomeCommand(%q): expected an error", command)
		}
	}
}

func TestValidateHomeCommandLegacyTargets(t *testing.T) {
	payload := `{
      "commands": [
        {
          "command": "living room ceiling on|off",
          "target": "living room ceiling",
          "targets": ["living room ceiling"],
          "actions": ["on", "off"],
          "values": {"state": ["on", "off"]}
        }
      ]
    }`
	catalogue, err := parseHomeCommandCatalogue([]byte(payload))
	if err != nil {
		t.Fatalf("parse catalogue: %v", err)
	}
	original := homeCatalogue
	homeCatalogue = catalogue
	t.Cleanup(func() { homeCatalogue = original })

	if err := validateHomeCommand("livingroom lights off"); err != nil {
		t.Errorf("legacy livingroom ceiling command rejected: %v", err)
	}
	if err := validateHomeCommand("living room lamp on"); err == nil {
		t.Error("lamp command accepted without the living room lamp form")
	}
	if err := validateHomeCommand("living room light on"); err == nil {
		t.Error("spaced living room light accepted without the living room lamp form")
	}
}

func TestShortcutsDisabledWithoutCatalogue(t *testing.T) {
	originalCatalogue, originalURL, originalShortcuts := homeCatalogue, homeCommandURL, shortcuts
	t.Cleanup(func() {
		homeCatalogue, homeCommandURL, shortcuts = originalCatalogue, originalURL, originalShortcuts
	})
	homeCatalogue = nil

	var homeHits, customHits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/custom" {
			customHits.Add(1)
		} else {
			homeHits.Add(1)
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	homeCommandURL = server.URL + "/home?token=secret"

	for _, command := range []string{"kitchen light off", "livingroom lights off", "building door open", "office lights brightness 50"} {
		if err := validateHomeCommand(command); err == nil {
			t.Errorf("validateHomeCommand(%q) accepted without a catalogue", command)
		}
	}
	for _, command := range []string{"kitchen light off", "office lights brightness ${1}"} {
		if _, err := newHomeShortcut(`^test\W*$`, command); err == nil {
			t.Errorf("newHomeShortcut(%q) accepted without a catalogue", command)
		}
	}

	compiled, cleaned, err := compileShortcutPattern(`^kitchen off\W*$`)
	if err != nil {
		t.Fatalf("compileShortcutPattern: %v", err)
	}
	compiledTemplate, cleanedTemplate, err := compileShortcutPattern(`^office (\d+) percent\W*$`)
	if err != nil {
		t.Fatalf("compileShortcutPattern: %v", err)
	}
	templateURL, err := buildHomeCommandURL("office lights brightness ${1}")
	if err != nil {
		t.Fatalf("buildHomeCommandURL: %v", err)
	}
	staticURL, err := buildHomeCommandURL("kitchen light off")
	if err != nil {
		t.Fatalf("buildHomeCommandURL: %v", err)
	}
	tests := []struct {
		pattern    *regexp.Regexp
		rawPattern string
		transcript string
		url        string
	}{
		{compiled, cleaned, "kitchen off.", staticURL},
		{compiledTemplate, cleanedTemplate, "office 50 percent.", templateURL},
	}
	for _, test := range tests {
		shortcuts = []shortcut{{Pattern: test.pattern, rawPattern: test.rawPattern, URL: test.url}}
		matched, err := tryShortcut(test.transcript)
		if !matched || err == nil {
			t.Errorf("tryShortcut without catalogue: got matched=%t err=%v, want matched with error", matched, err)
		}
	}
	if homeHits.Load() != 0 {
		t.Errorf("home commands sent without catalogue: got %d, want 0", homeHits.Load())
	}

	shortcuts = []shortcut{{Pattern: compiled, rawPattern: cleaned, URL: server.URL + "/custom"}}
	matched, err := tryShortcut("kitchen off.")
	if !matched || err != nil {
		t.Fatalf("custom shortcut without catalogue: got matched=%t err=%v", matched, err)
	}
	if customHits.Load() != 1 {
		t.Errorf("custom shortcut hits without catalogue: got %d, want 1", customHits.Load())
	}
}

func TestTryShortcutRejectsHomeCommandBypassVariants(t *testing.T) {
	loadTestCatalogue(t)
	originalURL, originalShortcuts := homeCommandURL, shortcuts
	t.Cleanup(func() {
		homeCommandURL, shortcuts = originalURL, originalShortcuts
	})
	originalLogWriter := log.Writer()
	var logBuffer bytes.Buffer
	log.SetOutput(&logBuffer)
	t.Cleanup(func() { log.SetOutput(originalLogWriter) })

	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	homeCommandURL = server.URL + "/secret-token?token=secret"

	compiled, cleaned, err := compileShortcutPattern(`^run\W*$`)
	if err != nil {
		t.Fatalf("compileShortcutPattern: %v", err)
	}
	compiledTemplate, cleanedTemplate, err := compileShortcutPattern(`^office (\d+) percent\W*$`)
	if err != nil {
		t.Fatalf("compileShortcutPattern: %v", err)
	}
	invalidURLs := []struct {
		pattern    *regexp.Regexp
		rawPattern string
		transcript string
		url        string
	}{
		{compiled, cleaned, "run", homeCommandURL + "&command=printer+off&extra=1"},
		{compiled, cleaned, "run", homeCommandURL + "&command=printer+off&command=tv+on"},
		{compiled, cleaned, "run", homeCommandURL + "&command=printer+off#frag"},
		{
			compiledTemplate, cleanedTemplate, "office 999 percent",
			server.URL + "/secret-token?token=secret&extra=1&command=office+lights+brightness+${1}",
		},
	}
	for _, test := range invalidURLs {
		shortcuts = []shortcut{{Pattern: test.pattern, rawPattern: test.rawPattern, URL: test.url}}
		matched, err := tryShortcut(test.transcript)
		if !matched || err == nil {
			t.Errorf("tryShortcut(%q): got matched=%t err=%v, want matched with error", test.url, matched, err)
		}
	}
	if hits.Load() != 0 {
		t.Errorf("invalid home command bypass variants were POSTed: hits=%d", hits.Load())
	}
	if strings.Contains(logBuffer.String(), "secret-token") || strings.Contains(logBuffer.String(), "printer off") {
		t.Errorf("bypass rejection leaked a secret or command: %s", logBuffer.String())
	}

	shortcuts = []shortcut{{
		Pattern: compiled, rawPattern: cleaned,
		URL: server.URL + "/secret-token?token=secret&extra=1&command=kitchen+light+on",
	}}
	matched, err := tryShortcut("run")
	if !matched || err != nil {
		t.Fatalf("valid same-endpoint custom shortcut: got matched=%t err=%v", matched, err)
	}
	if hits.Load() != 1 {
		t.Errorf("valid same-endpoint custom shortcut hits: got %d, want 1", hits.Load())
	}
}

func TestHomeShortcutCommandNormalizesEndpoint(t *testing.T) {
	originalURL := homeCommandURL
	t.Cleanup(func() { homeCommandURL = originalURL })
	homeCommandURL = "http://Example.COM:80/hook/?token=secret"

	tests := []struct {
		url         string
		wantCommand string
		want        bool
	}{
		{
			url:         "http://example.com/hook/?token=secret&command=kitchen+light+on",
			wantCommand: "kitchen light on",
			want:        true,
		},
		{
			url:         "http://EXAMPLE.com:80/hook/?token=secret&command=office+light+off",
			wantCommand: "office light off",
			want:        true,
		},
		{
			url: "http://example.com/%68ook/?token=secret&command=middle+bathroom+light+off",
		},
		{
			url: "http://example.com/%68ook?token=secret&command=kitchen+light+on",
		},
		{
			url: "http://example.com/hook?token=secret&command=kitchen+light+on",
		},
		{
			url: "http://example.com/a/../hook/?token=secret&command=office+light+off",
		},
		{
			url: "http://example.com:81/hook/?token=secret&command=kitchen+light+on",
		},
		{
			url: "https://example.com/hook/?token=secret&command=kitchen+light+on",
		},
		{
			url: "http://example.com/other?token=secret&command=kitchen+light+on",
		},
	}
	for _, test := range tests {
		command, ok := homeShortcutCommand(test.url)
		if ok != test.want || command != test.wantCommand {
			t.Errorf("homeShortcutCommand(%q): got (%q, %t), want (%q, %t)",
				test.url, command, ok, test.wantCommand, test.want)
		}
	}

	homeCommandURL = "http://user:pass@example.com:80/hook/?token=secret"
	authTests := []struct {
		url  string
		want bool
	}{
		{"http://user:pass@EXAMPLE.com/hook/?token=secret&command=kitchen+light+on", true},
		{"http://user:other@example.com/hook/?token=secret&command=kitchen+light+on", false},
		{"http://example.com/hook/?token=secret&command=kitchen+light+on", false},
	}
	for _, test := range authTests {
		if _, ok := homeShortcutCommand(test.url); ok != test.want {
			t.Errorf("homeShortcutCommand(%q) auth match: got %t, want %t", test.url, ok, test.want)
		}
	}
}

func TestHomeCommandQueryShortcutsBlockedWithoutHomeURL(t *testing.T) {
	originalURL, originalShortcuts, originalPassword := homeCommandURL, shortcuts, apiPassword
	t.Cleanup(func() {
		homeCommandURL, shortcuts, apiPassword = originalURL, originalShortcuts, originalPassword
	})
	homeCommandURL = ""
	apiPassword = "test-password"

	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	compiled, cleaned, err := compileShortcutPattern(`^run\W*$`)
	if err != nil {
		t.Fatalf("compileShortcutPattern: %v", err)
	}
	compiledTemplate, cleanedTemplate, err := compileShortcutPattern(`^office (\d+) percent\W*$`)
	if err != nil {
		t.Fatalf("compileShortcutPattern: %v", err)
	}
	blocked := []struct {
		pattern    *regexp.Regexp
		rawPattern string
		transcript string
		url        string
	}{
		{compiled, cleaned, "run", server.URL + "/hook?command=printer+off"},
		{compiled, cleaned, "run", server.URL + "/hook?extra=1&%63ommand=printer+off"},
		{
			compiledTemplate, cleanedTemplate, "office 50 percent",
			server.URL + "/hook?command=office+lights+brightness+${1}",
		},
	}
	for _, test := range blocked {
		shortcuts = []shortcut{{Pattern: test.pattern, rawPattern: test.rawPattern, URL: test.url}}
		matched, err := tryShortcut(test.transcript)
		if !matched || err == nil {
			t.Errorf("tryShortcut without HOME_COMMAND_URL (%q): got matched=%t err=%v, want matched with error", test.url, matched, err)
		}
	}
	if hits.Load() != 0 {
		t.Errorf("command-query shortcuts POSTed without HOME_COMMAND_URL: hits=%d", hits.Load())
	}

	for _, allowedURL := range []string{
		server.URL + "/hook?foo=bar",
		server.URL + "/hook?note=command",
	} {
		shortcuts = []shortcut{{Pattern: compiled, rawPattern: cleaned, URL: allowedURL}}
		matched, err := tryShortcut("run")
		if !matched || err != nil {
			t.Fatalf("custom webhook without command query (%q): got matched=%t err=%v", allowedURL, matched, err)
		}
	}
	if hits.Load() != 2 {
		t.Errorf("allowed custom webhook hits: got %d, want 2", hits.Load())
	}

	path := setupShortcutsFile(t, "[]\n")
	request := func(body string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/shortcuts", strings.NewReader(body))
		req.SetBasicAuth("", apiPassword)
		handlePostShortcuts(recorder, req)
		return recorder
	}
	pair := func(regex string, url string) string {
		data, err := json.Marshal([2]string{regex, url})
		if err != nil {
			t.Fatalf("marshal pair: %v", err)
		}
		return string(data)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read shortcuts file: %v", err)
	}
	if recorder := request(pair(`^blocked$`, server.URL+"/hook?command=printer+off")); recorder.Code != http.StatusBadRequest {
		t.Errorf("POST command-query shortcut without HOME_COMMAND_URL: got %d, want 400", recorder.Code)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
		t.Errorf("rejected POST modified shortcuts file: %v", err)
	}
	if recorder := request(pair(`^allowed$`, server.URL+"/hook?foo=bar")); recorder.Code != http.StatusCreated {
		t.Errorf("POST custom webhook without command query: got %d, want 201", recorder.Code)
	}
}

func TestShortcutEquivalentEscapedPathUsesCustomValidationWithoutRewrite(t *testing.T) {
	loadTestCatalogue(t)
	originalURL, originalShortcuts := homeCommandURL, shortcuts
	t.Cleanup(func() {
		homeCommandURL, shortcuts = originalURL, originalShortcuts
	})

	type receivedRequest struct {
		escapedPath string
		command     string
	}
	requests := make(chan receivedRequest, 2)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests <- receivedRequest{
			escapedPath: request.URL.EscapedPath(),
			command:     request.URL.Query().Get("command"),
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	homeCommandURL = server.URL + "/hook?token=secret"

	compiled, cleaned, err := compileShortcutPattern(`^run\W*$`)
	if err != nil {
		t.Fatalf("compileShortcutPattern: %v", err)
	}

	validURL := server.URL + "/%68ook?token=secret&command=kitchen+light+on"
	shortcuts = []shortcut{{Pattern: compiled, rawPattern: cleaned, URL: validURL}}
	matched, err := tryShortcut("run")
	if !matched || err != nil {
		t.Fatalf("valid equivalent escaped path: got matched=%t err=%v", matched, err)
	}
	got := <-requests
	if got.escapedPath != "/%68ook" || got.command != "kitchen light on" {
		t.Errorf("received request: got escaped path %q command %q, want /%%68ook and kitchen light on", got.escapedPath, got.command)
	}

	invalidURL := server.URL + "/%68ook?token=secret&command=printer+off"
	shortcuts = []shortcut{{Pattern: compiled, rawPattern: cleaned, URL: invalidURL}}
	matched, err = tryShortcut("run")
	if !matched || err == nil {
		t.Fatalf("invalid equivalent escaped path: got matched=%t err=%v, want matched with error", matched, err)
	}
	select {
	case request := <-requests:
		t.Errorf("invalid equivalent escaped path was POSTed: %+v", request)
	default:
	}
}

func TestShortcutRedirectDestinationsAreGuarded(t *testing.T) {
	loadTestCatalogue(t)
	originalURL, originalShortcuts := homeCommandURL, shortcuts
	t.Cleanup(func() {
		homeCommandURL, shortcuts = originalURL, originalShortcuts
	})

	compiled, cleaned, err := compileShortcutPattern(`^run\W*$`)
	if err != nil {
		t.Fatalf("compileShortcutPattern: %v", err)
	}
	var invalidHits, validHits, unrelatedHits atomic.Int32
	var validMethod string
	var validCommand string
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/start307", "/start308", "/start302":
			status := http.StatusTemporaryRedirect
			if request.URL.Path == "/start308" {
				status = http.StatusPermanentRedirect
			} else if request.URL.Path == "/start302" {
				status = http.StatusFound
			}
			http.Redirect(writer, request, server.URL+"/secret-token?token=secret&command=printer+off", status)
		case "/secret-token":
			if request.URL.Query().Get("command") == "printer off" {
				invalidHits.Add(1)
			} else {
				validHits.Add(1)
				validMethod = request.Method
				validCommand = request.URL.Query().Get("command")
			}
			writer.WriteHeader(http.StatusOK)
		case "/start-valid":
			http.Redirect(writer, request, server.URL+"/secret-token?token=secret&command=kitchen+light+on", http.StatusTemporaryRedirect)
		case "/unrelated":
			http.Redirect(writer, request, server.URL+"/final?foo=bar", http.StatusTemporaryRedirect)
		case "/final":
			unrelatedHits.Add(1)
			writer.WriteHeader(http.StatusOK)
		case "/loop":
			http.Redirect(writer, request, server.URL+"/loop", http.StatusTemporaryRedirect)
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	homeCommandURL = server.URL + "/secret-token?token=secret"

	for _, path := range []string{"/start307", "/start308", "/start302"} {
		shortcuts = []shortcut{{Pattern: compiled, rawPattern: cleaned, URL: server.URL + path}}
		matched, err := tryShortcut("run")
		if !matched || err == nil {
			t.Errorf("redirect %s: got matched=%t err=%v, want matched with error", path, matched, err)
		}
	}
	if invalidHits.Load() != 0 {
		t.Errorf("invalid redirect destinations reached: hits=%d", invalidHits.Load())
	}

	shortcuts = []shortcut{{Pattern: compiled, rawPattern: cleaned, URL: server.URL + "/start-valid"}}
	matched, err := tryShortcut("run")
	if !matched || err != nil {
		t.Fatalf("valid redirect: got matched=%t err=%v", matched, err)
	}
	if validHits.Load() != 1 || validMethod != http.MethodPost || validCommand != "kitchen light on" {
		t.Errorf("valid redirect: hits=%d method=%s command=%q", validHits.Load(), validMethod, validCommand)
	}

	shortcuts = []shortcut{{Pattern: compiled, rawPattern: cleaned, URL: server.URL + "/unrelated"}}
	matched, err = tryShortcut("run")
	if !matched || err != nil {
		t.Fatalf("unrelated redirect: got matched=%t err=%v", matched, err)
	}
	if unrelatedHits.Load() != 1 {
		t.Errorf("unrelated redirect hits: got %d, want 1", unrelatedHits.Load())
	}

	var loopHits atomic.Int32
	var loopServer *httptest.Server
	loopServer = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		loopHits.Add(1)
		http.Redirect(writer, request, loopServer.URL+"/loop", http.StatusTemporaryRedirect)
	}))
	defer loopServer.Close()
	shortcuts = []shortcut{{Pattern: compiled, rawPattern: cleaned, URL: loopServer.URL + "/loop"}}
	matched, err = tryShortcut("run")
	if !matched || err == nil {
		t.Fatalf("redirect loop: got matched=%t err=%v, want matched with error", matched, err)
	}
	if loopHits.Load() != 10 {
		t.Errorf("redirect loop hits: got %d, want 10", loopHits.Load())
	}

	shortcuts = []shortcut{{Pattern: compiled, rawPattern: cleaned, URL: server.URL + "/unrelated"}}
	homeCommandURL = ""
	matched, err = tryShortcut("run")
	if !matched || err != nil {
		t.Fatalf("unrelated redirect without HOME_COMMAND_URL: got matched=%t err=%v", matched, err)
	}
	shortcuts = []shortcut{{Pattern: compiled, rawPattern: cleaned, URL: server.URL + "/start307"}}
	matched, err = tryShortcut("run")
	if !matched || err == nil {
		t.Errorf("command redirect without HOME_COMMAND_URL: got matched=%t err=%v, want matched with error", matched, err)
	}
}

func TestShortcutAPIValidatesRecognizedHomeQueries(t *testing.T) {
	originalURL, originalPassword := homeCommandURL, apiPassword
	t.Cleanup(func() {
		homeCommandURL, apiPassword = originalURL, originalPassword
	})
	homeCommandURL = "https://gweet.example/hook?token=secret"
	apiPassword = "test-password"

	request := func(method string, index int, body string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		req := httptest.NewRequest(method, "/shortcuts", strings.NewReader(body))
		req.SetBasicAuth("", apiPassword)
		switch method {
		case http.MethodPost:
			handlePostShortcuts(recorder, req)
		case http.MethodPut:
			handlePutShortcut(recorder, req, index)
		default:
			t.Fatalf("unexpected method %s", method)
		}
		return recorder
	}
	pairBody := func(regex string, shortcutURL string) string {
		data, err := json.Marshal([2]string{regex, shortcutURL})
		if err != nil {
			t.Fatalf("marshal pair: %v", err)
		}
		return string(data)
	}

	t.Run("create", func(t *testing.T) {
		path := setupShortcutsFile(t, "[]\n")
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read shortcuts file: %v", err)
		}
		invalidURLs := []string{}
		printerOff, err := buildHomeCommandURL("printer off")
		if err != nil {
			t.Fatalf("buildHomeCommandURL: %v", err)
		}
		invalidURLs = append(invalidURLs,
			printerOff,
			printerOff+"&extra=1",
			"https://gweet.example/%68ook?token=secret&command=printer+off",
		)
		template, err := buildHomeCommandURL("office lights brightness ${1}")
		if err != nil {
			t.Fatalf("buildHomeCommandURL: %v", err)
		}
		invalidURLs = append(invalidURLs, template)
		for _, invalidURL := range invalidURLs {
			recorder := request(http.MethodPost, 0, pairBody(`^test$`, invalidURL))
			if recorder.Code != http.StatusBadRequest {
				t.Errorf("POST invalid home command %q: got %d, want 400", invalidURL, recorder.Code)
			}
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read shortcuts file: %v", err)
		}
		if !bytes.Equal(before, after) {
			t.Errorf("failed POST modified the shortcuts file")
		}

		validTemplate, err := buildHomeCommandURL("office lights brightness ${1}")
		if err != nil {
			t.Fatalf("buildHomeCommandURL: %v", err)
		}
		recorder := request(http.MethodPost, 0, pairBody(`^office (\d+) percent\W*$`, validTemplate))
		if recorder.Code != http.StatusCreated {
			t.Errorf("POST valid template: got %d, want 201: %s", recorder.Code, recorder.Body.String())
		}
		encodedURL := "https://gweet.example/%68ook?token=secret&command=kitchen+light+on"
		recorder = request(http.MethodPost, 0, pairBody(`^encoded$`, encodedURL))
		if recorder.Code != http.StatusCreated {
			t.Errorf("POST equivalent encoded path: got %d, want 201: %s", recorder.Code, recorder.Body.String())
		}
		loaded, err := loadShortcuts(path)
		if err != nil {
			t.Fatalf("load shortcuts: %v", err)
		}
		foundEncoded := false
		for _, entry := range loaded {
			if entry.URL == encodedURL {
				foundEncoded = true
			}
		}
		if !foundEncoded {
			t.Errorf("stored shortcut destination was rewritten: %+v", loaded)
		}

		custom := request(http.MethodPost, 0, pairBody(`^custom$`, "http://custom.example/hook"))
		if custom.Code != http.StatusCreated {
			t.Errorf("POST custom shortcut: got %d, want 201", custom.Code)
		}
	})

	t.Run("update", func(t *testing.T) {
		existing, err := buildHomeCommandURL("kitchen light on")
		if err != nil {
			t.Fatalf("buildHomeCommandURL: %v", err)
		}
		initial, err := json.Marshal([][2]string{{`^old$`, existing}})
		if err != nil {
			t.Fatalf("marshal initial shortcuts: %v", err)
		}
		path := setupShortcutsFile(t, string(initial))
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read shortcuts file: %v", err)
		}
		printerOff, err := buildHomeCommandURL("printer off")
		if err != nil {
			t.Fatalf("buildHomeCommandURL: %v", err)
		}
		recorder := request(http.MethodPut, 0, pairBody(`^new$`, printerOff))
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("PUT invalid home command: got %d, want 400", recorder.Code)
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read shortcuts file: %v", err)
		}
		if !bytes.Equal(before, after) {
			t.Errorf("failed PUT modified the shortcuts file")
		}
		recorder = request(http.MethodPut, 0, pairBody(`^new$`, "http://custom.example/hook"))
		if recorder.Code != http.StatusOK {
			t.Errorf("PUT custom shortcut: got %d, want 200: %s", recorder.Code, recorder.Body.String())
		}
	})
}

// TestShortcutTools_createAndMatchWithoutBackend covers the full acceptance flow: the
// model creates a shortcut through a tool call, and the next matching utterance POSTs
// the home command without calling the backend again.
func TestShortcutTools_createAndMatchWithoutBackend(t *testing.T) {
	loadTestCatalogue(t)
	originalLogWriter := log.Writer()
	var logBuffer bytes.Buffer
	log.SetOutput(&logBuffer)
	t.Cleanup(func() { log.SetOutput(originalLogWriter) })

	originalPath, originalURL, originalShortcuts := shortcutsFilePath, homeCommandURL, shortcuts
	t.Cleanup(func() {
		shortcutsFilePath, homeCommandURL, shortcuts = originalPath, originalURL, originalShortcuts
	})
	shortcutsFilePath = filepath.Join(t.TempDir(), "shortcuts.json")
	if err := os.WriteFile(shortcutsFilePath, []byte("[]\n"), 0o600); err != nil {
		t.Fatalf("write shortcuts file: %v", err)
	}
	shortcuts = nil

	type homeCommandRequest struct {
		method  string
		command string
		bodyLen int
	}
	homeRequests := make(chan homeCommandRequest, 1)
	homeServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body := make([]byte, 16)
		read, _ := request.Body.Read(body)
		homeRequests <- homeCommandRequest{
			method:  request.Method,
			command: request.URL.Query().Get("command"),
			bodyLen: read,
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer homeServer.Close()
	homeCommandURL = homeServer.URL + "/secret-token"

	type chatRequest struct {
		Model    string               `json:"model"`
		Messages []chatMessage        `json:"messages"`
		Tools    []chatToolDefinition `json:"tools"`
	}
	chatRequests := make(chan chatRequest, 2)
	var chatCalls atomic.Int32
	chatServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var body chatRequest
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
			http.Error(writer, "invalid JSON", http.StatusBadRequest)
			return
		}
		chatRequests <- body
		writer.Header().Set("Content-Type", "application/json")
		if chatCalls.Add(1) == 1 {
			json.NewEncoder(writer).Encode(map[string]any{
				"choices": []any{map[string]any{
					"message": map[string]any{
						"role": "assistant",
						"tool_calls": []any{map[string]any{
							"id":   "call_1",
							"type": "function",
							"function": map[string]any{
								"name":      "create_shortcut",
								"arguments": `{"regex":"^movie time\\W*$","command":"livingroom lights off"}`,
							},
						}},
					},
				}},
			})
			return
		}
		json.NewEncoder(writer).Encode(map[string]any{
			"choices": []any{map[string]any{
				"message": map[string]any{"role": "assistant", "content": "Okay."},
			}},
		})
	}))
	defer chatServer.Close()

	connection := &connectionState{
		deviceName: "kitchen",
		backend: &chatBackend{
			Name:    "test",
			BaseURL: chatServer.URL,
			APIKey:  "key",
			Model:   "test-model",
			Tools:   true,
		},
	}
	reply, _, err := connection.requestReply("create a movie shortcut")
	if err != nil {
		t.Fatalf("requestReply: %v", err)
	}
	if reply != "Okay." {
		t.Errorf("reply: got %q, want Okay.", reply)
	}

	firstChat := <-chatRequests
	if len(firstChat.Tools) != len(enabledToolDefinitions()) {
		t.Errorf("tools offered: got %d, want %d", len(firstChat.Tools), len(enabledToolDefinitions()))
	}
	secondChat := <-chatRequests
	for _, message := range secondChat.Messages {
		if strings.Contains(message.Content, homeCommandURL) || strings.Contains(message.Content, "secret-token") {
			t.Errorf("chat request leaked the home command URL: %q", message.Content)
		}
	}
	lastChatMessage := secondChat.Messages[len(secondChat.Messages)-1]
	if lastChatMessage.Role != "tool" || !strings.Contains(lastChatMessage.Content, "created shortcut") {
		t.Errorf("create_shortcut tool result: got %+v", lastChatMessage)
	}

	// The next utterance matches the new shortcut and must not call the backend.
	chatCallsBefore := chatCalls.Load()
	pipeline := &pipelineState{transcriptChannel: make(chan string, 1)}
	pipeline.transcriptChannel <- "Movie time."
	written := &bytes.Buffer{}
	if err := runPipelineResponse(written, pipeline, connection, "http://tone", "http://error", "http://reply"); err != nil {
		t.Fatalf("runPipelineResponse: %v", err)
	}
	if got := chatCalls.Load(); got != chatCallsBefore {
		t.Errorf("backend was called for a shortcut match: calls went from %d to %d", chatCallsBefore, got)
	}
	gotHome := <-homeRequests
	if gotHome.method != http.MethodPost || gotHome.command != "livingroom lights off" || gotHome.bodyLen != 0 {
		t.Errorf("matched shortcut home request: got %+v", gotHome)
	}
	if strings.Contains(logBuffer.String(), homeCommandURL) || strings.Contains(logBuffer.String(), "secret-token") {
		t.Errorf("log leaked the home command URL: %s", logBuffer.String())
	}
}

// TestShortcutTools_validationAndCustomGuards verifies list output and all no-write
// validation failures, plus updating and deleting home shortcuts while refusing custom
// ones.
func TestShortcutTools_validationAndCustomGuards(t *testing.T) {
	originalURL := homeCommandURL
	t.Cleanup(func() { homeCommandURL = originalURL })
	homeCommandURL = "http://home.example/secret-token"

	homeURL, err := buildHomeCommandURL("bedroom lights off")
	if err != nil {
		t.Fatalf("buildHomeCommandURL: %v", err)
	}
	initial, err := json.Marshal([][2]string{
		{"^custom\\W*$", "http://custom.example/secret-hook"},
		{"^bedroom off\\W*$", homeURL},
	})
	if err != nil {
		t.Fatalf("marshal initial shortcuts: %v", err)
	}
	path := setupShortcutsFile(t, string(initial))

	listResult := executeToolCall(context.Background(), shortcutToolCall("list_shortcuts", `{}`))
	if strings.HasPrefix(listResult, "failed:") {
		t.Fatalf("list_shortcuts failed: %s", listResult)
	}
	for _, secret := range []string{homeCommandURL, "secret-token", "custom.example", "secret-hook"} {
		if strings.Contains(listResult, secret) {
			t.Errorf("list_shortcuts leaked %q: %s", secret, listResult)
		}
	}
	var entries []shortcutToolEntry
	if err := json.Unmarshal([]byte(listResult), &entries); err != nil {
		t.Fatalf("parse list_shortcuts result %q: %v", listResult, err)
	}
	if len(entries) != 2 {
		t.Fatalf("list_shortcuts returned %d entries, want 2: %s", len(entries), listResult)
	}
	if entries[0].Index != 0 || entries[0].Regex != `^custom\W*$` || !entries[0].Custom || entries[0].Command != nil {
		t.Errorf("custom entry: got %+v", entries[0])
	}
	if entries[1].Index != 1 || entries[1].Regex != `^bedroom off\W*$` || entries[1].Custom ||
		entries[1].Command == nil || *entries[1].Command != "bedroom lights off" {
		t.Errorf("home entry: got %+v", entries[1])
	}

	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read shortcuts file: %v", err)
	}
	failures := []struct {
		name      string
		tool      string
		arguments string
	}{
		{"unanchored regex", "create_shortcut", `{"regex":"movie time\\W*$","command":"livingroom lights off"}`},
		{"missing end anchor", "create_shortcut", `{"regex":"^movie time\\W*","command":"livingroom lights off"}`},
		{"alternation outside anchors", "create_shortcut", `{"regex":"^movie|time$","command":"livingroom lights off"}`},
		{"escaped end anchor", "create_shortcut", `{"regex":"^movie\\$","command":"livingroom lights off"}`},
		{"invalid command", "create_shortcut", `{"regex":"^movie time\\W*$","command":"kitchen lights blink"}`},
		{"missing numeric group", "create_shortcut", `{"regex":"^office (\\d+)\\W*$","command":"office lights brightness ${2}"}`},
		{"missing named group", "create_shortcut", `{"regex":"^office (?P<percent>\\d+)\\W*$","command":"office lights brightness ${level}"}`},
		{"invalid regex", "create_shortcut", `{"regex":"^movie [\\W*$","command":"livingroom lights off"}`},
		{"update custom shortcut", "update_shortcut", `{"index":0,"regex":"^new\\W*$","command":"kitchen lights on"}`},
		{"delete custom shortcut", "delete_shortcut", `{"index":0}`},
		{"update out of range", "update_shortcut", `{"index":9,"regex":"^new\\W*$","command":"kitchen lights on"}`},
		{"delete out of range", "delete_shortcut", `{"index":9}`},
		{"missing index", "delete_shortcut", `{}`},
	}
	for _, test := range failures {
		t.Run(test.name, func(t *testing.T) {
			result := executeToolCall(context.Background(), shortcutToolCall(test.tool, test.arguments))
			if !strings.HasPrefix(result, "failed:") {
				t.Errorf("got %q, want a failed tool result", result)
			}
			if strings.Contains(result, homeCommandURL) || strings.Contains(result, "secret-token") ||
				strings.Contains(result, "custom.example") || strings.Contains(result, "secret-hook") {
				t.Errorf("failure result leaked a URL: %q", result)
			}
			after, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatalf("read shortcuts file: %v", readErr)
			}
			if !bytes.Equal(before, after) {
				t.Errorf("failed tool call modified the shortcuts file: got %s, want %s", after, before)
			}
		})
	}

	updateResult := executeToolCall(context.Background(), shortcutToolCall("update_shortcut",
		`{"index":1,"regex":"^movie time\\W*$","command":"livingroom lights off"}`))
	if strings.HasPrefix(updateResult, "failed:") {
		t.Fatalf("update home shortcut failed: %s", updateResult)
	}
	listResult = executeToolCall(context.Background(), shortcutToolCall("list_shortcuts", `{}`))
	if err := json.Unmarshal([]byte(listResult), &entries); err != nil {
		t.Fatalf("parse updated list %q: %v", listResult, err)
	}
	if len(entries) != 2 || entries[1].Regex != `^movie time\W*$` ||
		entries[1].Command == nil || *entries[1].Command != "livingroom lights off" {
		t.Errorf("updated home entry: got %+v", entries[1])
	}

	deleteResult := executeToolCall(context.Background(), shortcutToolCall("delete_shortcut", `{"index":1}`))
	if strings.HasPrefix(deleteResult, "failed:") {
		t.Fatalf("delete home shortcut failed: %s", deleteResult)
	}
	listResult = executeToolCall(context.Background(), shortcutToolCall("list_shortcuts", `{}`))
	if err := json.Unmarshal([]byte(listResult), &entries); err != nil {
		t.Fatalf("parse deleted list %q: %v", listResult, err)
	}
	if len(entries) != 1 || !entries[0].Custom {
		t.Errorf("list after delete: got %+v", entries)
	}
}

// TestNewHomeShortcut_automationCommands verifies that shortcuts accept the plain and
// per-room automation command forms while rejecting rooms brain2 has no automation for.
func TestNewHomeShortcut_automationCommands(t *testing.T) {
	loadTestCatalogue(t)
	originalURL := homeCommandURL
	t.Cleanup(func() { homeCommandURL = originalURL })
	homeCommandURL = "http://home.example/secret-token"

	for _, command := range []string{"auto on", "auto office off"} {
		if _, err := newHomeShortcut("^test\\W*$", command); err != nil {
			t.Errorf("newHomeShortcut(%q): %v", command, err)
		}
	}
	if _, err := newHomeShortcut("^test\\W*$", "auto kitchen off"); err == nil {
		t.Error("newHomeShortcut accepted an automation command for the kitchen")
	}
}

// TestShortcutTools_acceptPlaceholderTemplates verifies that create_shortcut accepts
// numeric and named placeholders that exist in the regex, without a full home command
// check at creation, and that list_shortcuts shows the template unchanged.
func TestShortcutTools_acceptPlaceholderTemplates(t *testing.T) {
	originalURL := homeCommandURL
	t.Cleanup(func() { homeCommandURL = originalURL })
	homeCommandURL = "http://home.example/secret-token"
	setupShortcutsFile(t, "[]\n")

	numericResult := executeToolCall(context.Background(), shortcutToolCall("create_shortcut",
		`{"regex":"^office (\\d+) percent\\W*$","command":"office lights brightness ${1}"}`))
	if strings.HasPrefix(numericResult, "failed:") {
		t.Fatalf("numeric placeholder rejected: %s", numericResult)
	}
	namedResult := executeToolCall(context.Background(), shortcutToolCall("create_shortcut",
		`{"regex":"^office (?P<percent>\\d+) percent\\W*$","command":"office lights brightness ${percent}"}`))
	if strings.HasPrefix(namedResult, "failed:") {
		t.Fatalf("named placeholder rejected: %s", namedResult)
	}

	listResult := executeToolCall(context.Background(), shortcutToolCall("list_shortcuts", `{}`))
	var entries []shortcutToolEntry
	if err := json.Unmarshal([]byte(listResult), &entries); err != nil {
		t.Fatalf("parse list_shortcuts result %q: %v", listResult, err)
	}
	if len(entries) != 2 {
		t.Fatalf("list_shortcuts returned %d entries, want 2: %s", len(entries), listResult)
	}
	if entries[0].Command == nil || *entries[0].Command != "office lights brightness ${1}" {
		t.Errorf("numeric template entry: got %+v", entries[0])
	}
	if entries[1].Command == nil || *entries[1].Command != "office lights brightness ${percent}" {
		t.Errorf("named template entry: got %+v", entries[1])
	}
}

// TestTryShortcut_expandsQueryPlaceholders verifies capture expansion in query values,
// including URL re-encoding, named groups, $$ escapes, leaving the path untouched, and
// preserving every field whose value does not change byte-for-byte.
func TestTryShortcut_expandsQueryPlaceholders(t *testing.T) {
	originalURL, originalShortcuts := homeCommandURL, shortcuts
	t.Cleanup(func() {
		homeCommandURL, shortcuts = originalURL, originalShortcuts
	})
	originalLogWriter := log.Writer()
	var logBuffer bytes.Buffer
	log.SetOutput(&logBuffer)
	t.Cleanup(func() { log.SetOutput(originalLogWriter) })

	type shortcutRequest struct {
		path     string
		rawQuery string
		query    url.Values
	}
	requests := make(chan shortcutRequest, 8)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requests <- shortcutRequest{
			path:     request.URL.Path,
			rawQuery: request.URL.RawQuery,
			query:    request.URL.Query(),
		}
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	tests := []struct {
		name         string
		pattern      string
		transcript   string
		path         string
		rawQuery     string
		wantPath     string
		wantRawQuery string
		wantQuery    url.Values
	}{
		{
			name:         "capture with escaping and literal dollar",
			pattern:      `^say (.+)$`,
			transcript:   "say 100% & more",
			path:         "/hook",
			rawQuery:     "text=%24%7B1%7D&fixed=a%24%24b&literal=%24%24",
			wantPath:     "/hook",
			wantRawQuery: "text=100%25+%26+more&fixed=a%24b&literal=%24",
			wantQuery: url.Values{
				"text":    {"100% & more"},
				"fixed":   {"a$b"},
				"literal": {"$"},
			},
		},
		{
			name:         "named groups",
			pattern:      `^toggle (?P<device>\w+)\W*$`,
			transcript:   "toggle kettle.",
			path:         "/hook",
			rawQuery:     "device=%24%7Bdevice%7D&again=%24device&literal=%24%24",
			wantPath:     "/hook",
			wantRawQuery: "device=kettle&again=kettle&literal=%24",
			wantQuery: url.Values{
				"device":  {"kettle"},
				"again":   {"kettle"},
				"literal": {"$"},
			},
		},
		{
			name:         "braced placeholder before text",
			pattern:      `^level (\d+)$`,
			transcript:   "level 5",
			path:         "/hook",
			rawQuery:     "suffix=%24%7B1%7D0",
			wantPath:     "/hook",
			wantRawQuery: "suffix=50",
			wantQuery: url.Values{
				"suffix": {"50"},
			},
		},
		{
			name:         "path is not expanded",
			pattern:      `^open (\w+)$`,
			transcript:   "open door",
			path:         "/hook/$1",
			rawQuery:     "value=%241",
			wantPath:     "/hook/$1",
			wantRawQuery: "value=door",
			wantQuery: url.Values{
				"value": {"door"},
			},
		},
		{
			name:         "unchanged fields are preserved byte-for-byte",
			pattern:      `^say (\w+)$`,
			transcript:   "say hey",
			path:         "/hook",
			rawQuery:     "keep=hello+world&flag&bad=%ZZ&value=%24%7B1%7D&plain=abc",
			wantPath:     "/hook",
			wantRawQuery: "keep=hello+world&flag&bad=%ZZ&value=hey&plain=abc",
			wantQuery: url.Values{
				"keep":  {"hello world"},
				"value": {"hey"},
				"plain": {"abc"},
			},
		},
		{
			name:         "URL without placeholders is posted exactly as stored",
			pattern:      `^legacy$`,
			transcript:   "legacy",
			path:         "/hook",
			rawQuery:     "z=1&bare&spaced=hello+world&encoded=%7E&empty=",
			wantPath:     "/hook",
			wantRawQuery: "z=1&bare&spaced=hello+world&encoded=%7E&empty=",
			wantQuery: url.Values{
				"z":       {"1"},
				"spaced":  {"hello world"},
				"encoded": {"~"},
				"empty":   {""},
			},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			compiled, cleaned, err := compileShortcutPattern(test.pattern)
			if err != nil {
				t.Fatalf("compileShortcutPattern: %v", err)
			}
			shortcuts = []shortcut{{
				Pattern:    compiled,
				rawPattern: cleaned,
				URL:        server.URL + test.path + "?" + test.rawQuery,
			}}
			matched, err := tryShortcut(test.transcript)
			if !matched || err != nil {
				t.Fatalf("tryShortcut: got matched=%t err=%v, want matched with no error", matched, err)
			}
			var got shortcutRequest
			select {
			case got = <-requests:
			default:
				t.Fatal("shortcut did not POST")
			}
			if got.path != test.wantPath {
				t.Errorf("path: got %q, want %q", got.path, test.wantPath)
			}
			if got.rawQuery != test.wantRawQuery {
				t.Errorf("raw query: got %q, want %q", got.rawQuery, test.wantRawQuery)
			}
			for key, wantValues := range test.wantQuery {
				gotValues := got.query[key]
				if len(gotValues) != len(wantValues) {
					t.Errorf("query %q: got %q, want %q", key, gotValues, wantValues)
					continue
				}
				for index := range wantValues {
					if gotValues[index] != wantValues[index] {
						t.Errorf("query %q[%d]: got %q, want %q", key, index, gotValues[index], wantValues[index])
					}
				}
			}
		})
	}
}

// TestTryShortcut_homeCommandExpansionAndValidation verifies that templated home
// commands round-trip through the stored URL, expand at match time, and that an
// expansion which is not a valid home command is rejected without any POST.
func TestTryShortcut_homeCommandExpansionAndValidation(t *testing.T) {
	loadTestCatalogue(t)
	originalURL, originalShortcuts := homeCommandURL, shortcuts
	t.Cleanup(func() {
		homeCommandURL, shortcuts = originalURL, originalShortcuts
	})
	originalLogWriter := log.Writer()
	var logBuffer bytes.Buffer
	log.SetOutput(&logBuffer)
	t.Cleanup(func() { log.SetOutput(originalLogWriter) })

	var hits atomic.Int32
	commands := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		hits.Add(1)
		commands <- request.URL.Query().Get("command")
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	homeCommandURL = server.URL + "/secret-token"

	template := "office lights brightness ${1}"
	homeURL, err := buildHomeCommandURL(template)
	if err != nil {
		t.Fatalf("buildHomeCommandURL: %v", err)
	}
	if command, ok := homeShortcutCommand(homeURL); !ok || command != template {
		t.Fatalf("templated home URL did not round-trip: got (%q, %t), want %q", command, ok, template)
	}
	compiled, cleaned, err := compileShortcutPattern(`^office (\d+) percent\W*$`)
	if err != nil {
		t.Fatalf("compileShortcutPattern: %v", err)
	}
	shortcuts = []shortcut{{Pattern: compiled, rawPattern: cleaned, URL: homeURL}}

	matched, err := tryShortcut("office 50 percent.")
	if !matched || err != nil {
		t.Fatalf("tryShortcut: got matched=%t err=%v, want matched with no error", matched, err)
	}
	if got := <-commands; got != "office lights brightness 50" {
		t.Errorf("expanded home command: got %q, want %q", got, "office lights brightness 50")
	}
	if !strings.Contains(logBuffer.String(), "office lights brightness 50") {
		t.Errorf("log should mention the expanded home command: %s", logBuffer.String())
	}
	if strings.Contains(logBuffer.String(), "${1}") {
		t.Errorf("log should not show the command template: %s", logBuffer.String())
	}

	hitsBefore := hits.Load()
	logBuffer.Reset()
	matched, err = tryShortcut("office 999 percent.")
	if !matched || err == nil {
		t.Fatalf("invalid expanded command: got matched=%t err=%v, want matched with error", matched, err)
	}
	if hits.Load() != hitsBefore {
		t.Errorf("invalid expanded command was POSTed: hits went from %d to %d", hitsBefore, hits.Load())
	}
	for _, text := range []string{err.Error(), logBuffer.String()} {
		for _, secret := range []string{homeCommandURL, "secret-token", "office lights brightness 999"} {
			if strings.Contains(text, secret) {
				t.Errorf("invalid expanded command leaked %q: %s", secret, text)
			}
		}
	}
}

// TestTryShortcut_rejectsGoodnightExpansion verifies that a templated home shortcut
// which expands to goodnight is rejected without any POST.
func TestTryShortcut_rejectsGoodnightExpansion(t *testing.T) {
	loadTestCatalogue(t)
	originalURL, originalShortcuts := homeCommandURL, shortcuts
	t.Cleanup(func() {
		homeCommandURL, shortcuts = originalURL, originalShortcuts
	})

	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	homeCommandURL = server.URL + "/secret-token"

	compiled, cleaned, err := compileShortcutPattern(`^say (\w+)\W*$`)
	if err != nil {
		t.Fatalf("compileShortcutPattern: %v", err)
	}
	homeURL, err := buildHomeCommandURL("$1")
	if err != nil {
		t.Fatalf("buildHomeCommandURL: %v", err)
	}
	shortcuts = []shortcut{{Pattern: compiled, rawPattern: cleaned, URL: homeURL}}

	matched, err := tryShortcut("say goodnight")
	if !matched || err == nil {
		t.Fatalf("goodnight expansion: got matched=%t err=%v, want matched with error", matched, err)
	}
	if hits.Load() != 0 {
		t.Errorf("goodnight expansion was POSTed: hits=%d", hits.Load())
	}
}

// TestTryShortcut_homeCommandWithDollarInBaseQuery verifies that a '$' in another query
// value of HOME_COMMAND_URL is not expanded or used to classify the shortcut, so an
// expanded command that fails validation is still rejected without any POST.
func TestTryShortcut_homeCommandWithDollarInBaseQuery(t *testing.T) {
	loadTestCatalogue(t)
	originalURL, originalShortcuts := homeCommandURL, shortcuts
	t.Cleanup(func() {
		homeCommandURL, shortcuts = originalURL, originalShortcuts
	})
	originalLogWriter := log.Writer()
	var logBuffer bytes.Buffer
	log.SetOutput(&logBuffer)
	t.Cleanup(func() { log.SetOutput(originalLogWriter) })

	var hits atomic.Int32
	commands := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		hits.Add(1)
		commands <- request.URL.Query().Get("command")
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	homeCommandURL = server.URL + "/secret-token?token=abc$1"

	houseURL, err := buildHomeCommandURL("office lights brightness ${1}")
	if err != nil {
		t.Fatalf("buildHomeCommandURL: %v", err)
	}
	compiled, cleaned, err := compileShortcutPattern(`^office (\d+) percent\W*$`)
	if err != nil {
		t.Fatalf("compileShortcutPattern: %v", err)
	}
	shortcuts = []shortcut{{Pattern: compiled, rawPattern: cleaned, URL: houseURL}}

	matched, err := tryShortcut("office 50 percent.")
	if !matched || err != nil {
		t.Fatalf("tryShortcut: got matched=%t err=%v, want matched with no error", matched, err)
	}
	if got := <-commands; got != "office lights brightness 50" {
		t.Errorf("expanded home command: got %q, want %q", got, "office lights brightness 50")
	}
	if hits.Load() != 1 {
		t.Fatalf("valid expansion hits: got %d, want 1", hits.Load())
	}

	logBuffer.Reset()
	matched, err = tryShortcut("office 999 percent.")
	if !matched || err == nil {
		t.Fatalf("invalid expanded command: got matched=%t err=%v, want matched with error", matched, err)
	}
	if hits.Load() != 1 {
		t.Errorf("invalid expanded command was POSTed: hits went from 1 to %d", hits.Load())
	}
	for _, text := range []string{err.Error(), logBuffer.String()} {
		for _, secret := range []string{homeCommandURL, "secret-token", "office lights brightness 999"} {
			if strings.Contains(text, secret) {
				t.Errorf("invalid expanded command leaked %q: %s", secret, text)
			}
		}
	}
}

// TestTryShortcut_customURLBecomingHomeURLIsValidated verifies that a custom shortcut
// whose URL only becomes a home URL after expansion still has its command validated,
// and that an invalid command is rejected without any POST.
func TestTryShortcut_customURLBecomingHomeURLIsValidated(t *testing.T) {
	loadTestCatalogue(t)
	originalURL, originalShortcuts := homeCommandURL, shortcuts
	t.Cleanup(func() {
		homeCommandURL, shortcuts = originalURL, originalShortcuts
	})
	originalLogWriter := log.Writer()
	var logBuffer bytes.Buffer
	log.SetOutput(&logBuffer)
	t.Cleanup(func() { log.SetOutput(originalLogWriter) })

	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		writer.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	homeCommandURL = server.URL + "/secret-token?token=abc"

	compiled, cleaned, err := compileShortcutPattern(`^run (\w+)$`)
	if err != nil {
		t.Fatalf("compileShortcutPattern: %v", err)
	}
	shortcuts = []shortcut{{
		Pattern:    compiled,
		rawPattern: cleaned,
		URL:        server.URL + "/secret-token?token=%241&command=office+lights+brightness+999",
	}}

	matched, err := tryShortcut("run abc")
	if !matched || err == nil {
		t.Fatalf("tryShortcut: got matched=%t err=%v, want matched with error", matched, err)
	}
	if hits.Load() != 0 {
		t.Errorf("invalid expanded home command was POSTed: hits=%d", hits.Load())
	}
	for _, text := range []string{err.Error(), logBuffer.String()} {
		for _, secret := range []string{homeCommandURL, "secret-token", "office lights brightness 999"} {
			if strings.Contains(text, secret) {
				t.Errorf("invalid expanded home command leaked %q: %s", secret, text)
			}
		}
	}
}

// TestEnabledToolDefinitions_shortcutsOnlyWhenSet verifies that the shortcut tools are
// not offered unless -shortcuts is configured.
func TestEnabledToolDefinitions_shortcutsOnlyWhenSet(t *testing.T) {
	originalPath := shortcutsFilePath
	t.Cleanup(func() { shortcutsFilePath = originalPath })

	shortcutsFilePath = ""
	homeTools := homeToolDefinitions()
	if got := len(enabledToolDefinitions()); got != len(homeTools)+1 {
		t.Errorf("without -shortcuts: got %d tools, want %d", got, len(homeTools)+1)
	}
	shortcutsFilePath = "shortcuts.json"
	if got := len(enabledToolDefinitions()); got != len(homeTools)+1+len(shortcutToolDefinitions) {
		t.Errorf("with -shortcuts: got %d tools, want %d",
			got, len(homeTools)+1+len(shortcutToolDefinitions))
	}
}

// TestTryShortcut_neverLeaksURL verifies that shortcut match logs and returned errors
// never contain the shortcut URL for either home or custom shortcuts.
func TestTryShortcut_neverLeaksURL(t *testing.T) {
	loadTestCatalogue(t)
	originalURL, originalShortcuts := homeCommandURL, shortcuts
	t.Cleanup(func() {
		homeCommandURL, shortcuts = originalURL, originalShortcuts
	})

	originalLogWriter := log.Writer()
	var logBuffer bytes.Buffer
	log.SetOutput(&logBuffer)
	t.Cleanup(func() { log.SetOutput(originalLogWriter) })

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	homeCommandURL = server.URL + "/secret-token"

	compiled, cleaned, err := compileShortcutPattern(`^kitchen off\W*$`)
	if err != nil {
		t.Fatalf("compileShortcutPattern: %v", err)
	}
	homeShortcutURL, err := buildHomeCommandURL("kitchen lights off")
	if err != nil {
		t.Fatalf("buildHomeCommandURL: %v", err)
	}
	shortcuts = []shortcut{{Pattern: compiled, rawPattern: cleaned, URL: homeShortcutURL}}

	matched, err := tryShortcut("kitchen off.")
	if !matched || err == nil {
		t.Fatalf("tryShortcut: got matched=%t err=%v, want matched with error", matched, err)
	}
	if strings.Contains(err.Error(), homeCommandURL) || strings.Contains(err.Error(), "secret-token") {
		t.Errorf("error leaked the home command URL: %v", err)
	}
	if !strings.Contains(logBuffer.String(), "kitchen lights off") {
		t.Errorf("log should mention the home command: %s", logBuffer.String())
	}
	if strings.Contains(logBuffer.String(), homeCommandURL) || strings.Contains(logBuffer.String(), "secret-token") {
		t.Errorf("log leaked the home command URL: %s", logBuffer.String())
	}

	t.Run("custom shortcut", func(t *testing.T) {
		logBuffer.Reset()
		compiled, cleaned, err := compileShortcutPattern(`^legacy\W*$`)
		if err != nil {
			t.Fatalf("compileShortcutPattern: %v", err)
		}
		customURL := server.URL + "/custom-secret"
		shortcuts = []shortcut{{Pattern: compiled, rawPattern: cleaned, URL: customURL}}
		matched, err := tryShortcut("legacy.")
		if !matched || err == nil {
			t.Fatalf("tryShortcut: got matched=%t err=%v, want matched with error", matched, err)
		}
		if strings.Contains(err.Error(), customURL) || strings.Contains(err.Error(), "custom-secret") {
			t.Errorf("error leaked the custom shortcut URL: %v", err)
		}
		if strings.Contains(logBuffer.String(), customURL) || strings.Contains(logBuffer.String(), "custom-secret") {
			t.Errorf("log leaked the custom shortcut URL: %s", logBuffer.String())
		}
	})
}
