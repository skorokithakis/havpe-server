package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testCataloguePayload = `{
  "commands": [
    {
      "command": "<room> light on|off",
      "target": "room lights",
      "targets": ["living room", "middle bathroom", "kitchen", "bedroom", "office", "hallway"],
      "actions": ["on", "off"],
      "values": {
        "room": ["living room", "middle bathroom", "kitchen", "bedroom", "office", "hallway"],
        "state": ["on", "off"]
      }
    },
    {
      "command": "<room> light brightness 0..100",
      "target": "room lights",
      "targets": ["middle bathroom", "kitchen", "bedroom", "office", "hallway"],
      "actions": ["brightness"],
      "values": {
        "room": ["middle bathroom", "kitchen", "bedroom", "office", "hallway"],
        "brightness": {"minimum": 0, "maximum": 100}
      }
    },
    {
      "command": "<room> light color RRGGBB",
      "target": "room lights",
      "targets": ["middle bathroom", "kitchen", "bedroom", "office", "hallway"],
      "actions": ["color"],
      "values": {
        "room": ["middle bathroom", "kitchen", "bedroom", "office", "hallway"],
        "color": "RRGGBB"
      }
    },
    {
      "command": "living room ceiling on|off",
      "target": "living room ceiling",
      "targets": ["living room ceiling"],
      "actions": ["on", "off"],
      "values": {"state": ["on", "off"]}
    },
    {
      "command": "living room ceiling brightness 0..100",
      "target": "living room ceiling",
      "targets": ["living room ceiling"],
      "actions": ["brightness"],
      "values": {"brightness": {"minimum": 0, "maximum": 100}}
    },
    {
      "command": "living room ceiling color RRGGBB",
      "target": "living room ceiling",
      "targets": ["living room ceiling"],
      "actions": ["color"],
      "values": {"color": "RRGGBB"}
    },
    {
      "command": "all lights on|off",
      "target": "all room lights",
      "targets": ["all"],
      "actions": ["on", "off"],
      "values": {"state": ["on", "off"]}
    },
    {
      "command": "christmas tree on|off",
      "target": "christmas tree",
      "targets": ["christmas tree"],
      "actions": ["on", "off"],
      "values": {}
    },
    {
      "command": "tv on|off",
      "target": "tv",
      "targets": ["tv"],
      "actions": ["on", "off"],
      "values": {}
    },
    {
      "command": "printer on|off",
      "target": "printer",
      "targets": ["printer"],
      "actions": ["on", "off"],
      "values": {}
    },
    {
      "command": "vacuum start|dock",
      "target": "vacuum",
      "targets": ["vacuum"],
      "actions": ["start", "dock"],
      "values": {"action": ["start", "dock"]}
    },
    {
      "command": "computer wake",
      "target": "computer",
      "targets": ["computer"],
      "actions": ["wake"],
      "values": {}
    },
    {
      "command": "automation on|off",
      "target": "automation",
      "targets": ["living room", "bedroom", "office", "hallway"],
      "actions": ["on", "off"],
      "values": {"state": ["on", "off"]}
    },
    {
      "command": "<room> automation on|off",
      "target": "room automation",
      "targets": ["living room", "middle bathroom", "bedroom", "office", "hallway"],
      "actions": ["on", "off"],
      "values": {
        "room": ["living room", "middle bathroom", "bedroom", "office", "hallway"],
        "state": ["on", "off"]
      }
    },
    {
      "command": "goodnight",
      "target": "house",
      "targets": ["house"],
      "actions": ["goodnight"],
      "values": {}
    },
    {
      "command": "bedroom projector on|off",
      "target": "bedroom projector",
      "targets": ["bedroom projector"],
      "actions": ["on", "off"],
      "values": {}
    },
    {
      "command": "future ac on|off",
      "target": "future ac",
      "targets": ["future ac"],
      "actions": ["on", "off"],
      "values": {}
    }
  ]
}`

func loadTestCatalogue(t *testing.T) *commandCatalogue {
	t.Helper()
	catalogue, err := parseHomeCommandCatalogue([]byte(testCataloguePayload))
	if err != nil {
		t.Fatalf("parse test catalogue: %v", err)
	}
	original := homeCatalogue
	homeCatalogue = catalogue
	t.Cleanup(func() { homeCatalogue = original })
	return catalogue
}

func TestLoadHomeCommandCatalogueParsesSupportedForms(t *testing.T) {
	var requestCount int
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		requestCount++
		if request.Method != http.MethodGet {
			t.Errorf("method: got %s, want GET", request.Method)
		}
		if request.URL.Path != "/api/commands" {
			t.Errorf("path: got %s, want /api/commands", request.URL.Path)
		}
		if request.Header.Get("Authorization") != "" {
			t.Errorf("unexpected Authorization header %q", request.Header.Get("Authorization"))
		}
		writer.Header().Set("Content-Type", "application/json")
		writer.Write([]byte(testCataloguePayload))
	}))
	defer server.Close()

	catalogue, err := loadHomeCommandCatalogue(server.URL + "/api/commands")
	if err != nil {
		t.Fatalf("loadHomeCommandCatalogue: %v", err)
	}
	if requestCount != 1 {
		t.Fatalf("request count: got %d, want 1", requestCount)
	}

	commands := make(map[string]catalogueCommand, len(catalogue.Commands))
	for _, command := range catalogue.Commands {
		commands[command.Command] = command
	}
	if len(commands) != 14 {
		t.Fatalf("got %d forms, want 14", len(commands))
	}
	if _, ok := commands["goodnight"]; ok {
		t.Error("goodnight form was exposed")
	}
	if _, ok := commands["bedroom projector on|off"]; ok {
		t.Error("projector form was exposed")
	}
	if _, ok := commands["future ac on|off"]; ok {
		t.Error("unknown form was exposed")
	}

	printer := commands["printer on|off"]
	if len(printer.Actions) != 1 || printer.Actions[0] != "on" {
		t.Errorf("printer actions: got %v, want [on]", printer.Actions)
	}

	globalAutomation := commands["automation on|off"]
	if len(globalAutomation.Targets) != 4 {
		t.Errorf("global automation targets: got %v, want the four affected rooms", globalAutomation.Targets)
	}
	if len(globalAutomation.Values.Room) != 0 {
		t.Errorf("global automation must not expose selectable rooms, got %v", globalAutomation.Values.Room)
	}
	roomAutomation := commands["<room> automation on|off"]
	if len(roomAutomation.Values.Room) != 5 || roomAutomation.Values.Room[1] != "middle bathroom" {
		t.Errorf("room automation rooms: got %v", roomAutomation.Values.Room)
	}

	brightness := commands["<room> light brightness 0..100"]
	if brightness.Values.Brightness == nil ||
		brightness.Values.Brightness.Minimum != 0 ||
		brightness.Values.Brightness.Maximum != 100 {
		t.Errorf("brightness range: got %+v, want 0..100", brightness.Values.Brightness)
	}
	color := commands["<room> light color RRGGBB"]
	if color.Values.Color != "RRGGBB" {
		t.Errorf("color value: got %q, want RRGGBB", color.Values.Color)
	}
	vacuum := commands["vacuum start|dock"]
	if len(vacuum.Actions) != 2 || vacuum.Actions[0] != "start" || vacuum.Actions[1] != "dock" {
		t.Errorf("vacuum actions: got %v, want [start dock]", vacuum.Actions)
	}
}

func TestLoadHomeCommandCatalogueRejectsUserinfoURL(t *testing.T) {
	var requests int
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		requests++
		writer.Write([]byte(testCataloguePayload))
	}))
	defer server.Close()

	withUserinfo := strings.Replace(server.URL, "http://", "http://user:pass@", 1)
	catalogue, err := loadHomeCommandCatalogue(withUserinfo + "/api/commands")
	if err == nil {
		t.Fatalf("expected an error for a catalogue URL with userinfo, got %+v", catalogue)
	}
	if requests != 0 {
		t.Fatalf("catalogue request was sent: got %d, want 0", requests)
	}
}

func TestParseHomeCommandCatalogueRejectsInconsistentForms(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{
			name: "partial room power actions",
			body: `{"commands":[{"command":"<room> light on|off","target":"room lights","targets":["kitchen"],"actions":["on"],"values":{"room":["kitchen"],"state":["on"]}}]}`,
		},
		{
			name: "room power state mismatch",
			body: `{"commands":[{"command":"<room> light on|off","target":"room lights","targets":["kitchen"],"actions":["on","off"],"values":{"room":["kitchen"],"state":["on"]}}]}`,
		},
		{
			name: "partial vacuum actions",
			body: `{"commands":[{"command":"vacuum start|dock","target":"vacuum","targets":["vacuum"],"actions":["start"],"values":{"action":["start"]}}]}`,
		},
		{
			name: "partial printer actions",
			body: `{"commands":[{"command":"printer on|off","target":"printer","targets":["printer"],"actions":["on"],"values":{}}]}`,
		},
		{
			name: "brightness rooms mismatch targets",
			body: `{"commands":[{"command":"<room> light brightness 0..100","target":"room lights","targets":["kitchen"],"actions":["brightness"],"values":{"room":["bedroom"],"brightness":{"minimum":0,"maximum":100}}}]}`,
		},
		{
			name: "brightness rooms empty",
			body: `{"commands":[{"command":"<room> light brightness 0..100","target":"room lights","targets":["kitchen"],"actions":["brightness"],"values":{"room":[],"brightness":{"minimum":0,"maximum":100}}}]}`,
		},
		{
			name: "color rooms mismatch targets",
			body: `{"commands":[{"command":"<room> light color RRGGBB","target":"room lights","targets":["kitchen"],"actions":["color"],"values":{"room":["bedroom"],"color":"RRGGBB"}}]}`,
		},
		{
			name: "color rooms empty",
			body: `{"commands":[{"command":"<room> light color RRGGBB","target":"room lights","targets":["kitchen"],"actions":["color"],"values":{"room":[],"color":"RRGGBB"}}]}`,
		},
		{
			name: "device unexpected state values",
			body: `{"commands":[{"command":"tv on|off","target":"tv","targets":["tv"],"actions":["on","off"],"values":{"state":["on","off"]}}]}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			catalogue, err := parseHomeCommandCatalogue([]byte(test.body))
			if err == nil {
				t.Fatalf("expected an error, got catalogue %+v", catalogue)
			}
		})
	}
}

func TestLoadHomeCommandCatalogueSupportsConfiguredSubsets(t *testing.T) {
	payload := `{
      "commands": [
        {
          "command": "tv on|off",
          "target": "tv",
          "targets": ["tv"],
          "actions": ["on", "off"],
          "values": {}
        }
      ]
    }`
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Write([]byte(payload))
	}))
	defer server.Close()

	catalogue, err := loadHomeCommandCatalogue(server.URL)
	if err != nil {
		t.Fatalf("loadHomeCommandCatalogue: %v", err)
	}
	if len(catalogue.Commands) != 1 || catalogue.Commands[0].Command != "tv on|off" {
		t.Fatalf("commands: got %+v, want only tv on|off", catalogue.Commands)
	}
}

func TestLoadHomeCommandCatalogueDisablesMalformedOrEmptyCatalogues(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{name: "error status", status: http.StatusServiceUnavailable, body: `{"commands":[]}`},
		{name: "invalid JSON", body: `{`},
		{name: "missing commands", body: `{}`},
		{name: "empty commands", body: `{"commands":[]}`},
		{name: "unknown forms only", body: `{"commands":[{"command":"exit everything","target":"house","targets":["house"],"actions":["exit"],"values":{}}]}`},
		{name: "known form missing actions", body: `{"commands":[{"command":"tv on|off","target":"tv","targets":["tv"],"values":{}}]}`},
		{name: "known form missing values", body: `{"commands":[{"command":"tv on|off","target":"tv","targets":["tv"],"actions":["on","off"]}]}`},
		{name: "room form missing room values", body: `{"commands":[{"command":"<room> light on|off","target":"room lights","targets":["kitchen"],"actions":["on","off"],"values":{"state":["on","off"]}}]}`},
		{name: "global automation with selectable rooms", body: `{"commands":[{"command":"automation on|off","target":"automation","targets":["bedroom"],"actions":["on","off"],"values":{"room":["bedroom"],"state":["on","off"]}}]}`},
		{name: "bad brightness range", body: `{"commands":[{"command":"<room> light brightness 0..100","target":"room lights","targets":["kitchen"],"actions":["brightness"],"values":{"room":["kitchen"],"brightness":{"minimum":0,"maximum":200}}}]}`},
		{name: "wrong values type", body: `{"commands":[{"command":"<room> light color RRGGBB","target":"room lights","targets":["kitchen"],"actions":["color"],"values":{"room":"kitchen","color":"RRGGBB"}}]}`},
		{name: "null targets", body: `{"commands":[{"command":"tv on|off","target":"tv","targets":null,"actions":["on","off"],"values":{}}]}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			status := test.status
			if status == 0 {
				status = http.StatusOK
			}
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				writer.WriteHeader(status)
				writer.Write([]byte(test.body))
			}))
			defer server.Close()

			catalogue, err := loadHomeCommandCatalogue(server.URL)
			if err == nil {
				t.Fatalf("expected an error, got catalogue %+v", catalogue)
			}
			if catalogue != nil {
				t.Fatalf("expected no catalogue, got %+v", catalogue)
			}
		})
	}
}

func TestLoadHomeCommandCatalogueDoesNotFollowRedirects(t *testing.T) {
	var targetRequests int
	target := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		targetRequests++
		writer.Write([]byte(testCataloguePayload))
	}))
	defer target.Close()
	redirect := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		http.Redirect(writer, request, target.URL, http.StatusFound)
	}))
	defer redirect.Close()

	catalogue, err := loadHomeCommandCatalogue(redirect.URL)
	if err == nil {
		t.Fatalf("expected an error, got catalogue %+v", catalogue)
	}
	if targetRequests != 0 {
		t.Fatalf("redirect target requests: got %d, want 0", targetRequests)
	}
}

func TestLoadHomeCommandCatalogueHasBoundedTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		<-request.Context().Done()
	}))
	defer server.Close()

	originalClient := homeCommandCatalogueClient
	homeCommandCatalogueClient = &http.Client{Timeout: 50 * time.Millisecond}
	t.Cleanup(func() { homeCommandCatalogueClient = originalClient })

	start := time.Now()
	catalogue, err := loadHomeCommandCatalogue(server.URL)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("expected a timeout error, got catalogue %+v", catalogue)
	}
	if !strings.Contains(strings.ToLower(err.Error()), "timeout") &&
		!strings.Contains(strings.ToLower(err.Error()), "deadline") {
		t.Fatalf("error %q does not look like a timeout", err)
	}
	if elapsed > time.Second {
		t.Fatalf("request took %v, expected the timeout to bound it", elapsed)
	}
}
