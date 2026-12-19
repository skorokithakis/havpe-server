package main

import (
	"bytes"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// processStartTime is when the process started, used for the dashboard's uptime and
// start time. A package-level value is enough because the server never restarts inside
// the process.
var processStartTime = time.Now()

// statusSonioxAPIKeySet, statusHomeCommandURLSet, statusSonioxRegion and
// statusSonioxVoice hold the startup configuration the dashboard reports. Only the
// presence of SONIOX_API_KEY and HOME_COMMAND_URL is kept, never their values, so the
// page can show whether each secret is set even when the service using it is off.
var (
	statusSonioxAPIKeySet   bool
	statusHomeCommandURLSet bool
	statusSonioxRegion      string
	statusSonioxVoice       string
)

// statusDeviceRecord is one device row on the dashboard. A record keyed by a configured
// DEVICE_HOST entry has an empty name until the device connects and its ESPHome name is
// learned from HelloResponse.
type statusDeviceRecord struct {
	name           string
	address        string
	backendName    string
	connected      bool
	connectedSince time.Time
	lostAt         time.Time
	lastWake       time.Time
}

// statusDevices is keyed by "device:<name>" once the device name is known, and by
// "host:<address>" for configured DEVICE_HOST entries that have not connected yet.
// Protected by statusDevicesMutex.
var (
	statusDevicesMutex sync.Mutex
	statusDevices      = map[string]*statusDeviceRecord{}
)

// statusAddHost registers a configured DEVICE_HOST entry so it appears on the dashboard
// before it has ever connected, while its ESPHome name is still unknown.
func statusAddHost(host string) {
	statusDevicesMutex.Lock()
	defer statusDevicesMutex.Unlock()
	key := "host:" + host
	if _, exists := statusDevices[key]; exists {
		return
	}
	statusDevices[key] = &statusDeviceRecord{address: host}
}

// statusDeviceConnected records that the named device connected at address using
// backendName. An unnamed DEVICE_HOST placeholder for the same address is removed even
// when a named record for the device already exists, because that placeholder is the
// host it just connected through; the named record is updated in place so a device that
// reconnects keeps its last wake time.
func statusDeviceConnected(name string, address string, backendName string) {
	statusDevicesMutex.Lock()
	defer statusDevicesMutex.Unlock()
	key := "device:" + name
	record := statusDevices[key]
	for hostKey, candidate := range statusDevices {
		if candidate.name == "" && candidate.address == address {
			delete(statusDevices, hostKey)
			if record == nil {
				record = candidate
			}
			break
		}
	}
	if record == nil {
		record = &statusDeviceRecord{}
	}
	record.name = name
	record.address = address
	record.backendName = backendName
	record.connected = true
	record.connectedSince = time.Now()
	record.lostAt = time.Time{}
	statusDevices[key] = record
}

// statusDeviceDisconnected marks the named device's record as lost.
func statusDeviceDisconnected(name string) {
	statusDevicesMutex.Lock()
	defer statusDevicesMutex.Unlock()
	record, exists := statusDevices["device:"+name]
	if !exists {
		return
	}
	record.connected = false
	record.lostAt = time.Now()
}

// statusRecordWake counts a started pipeline run and records the device's last wake time.
func statusRecordWake(name string) {
	statusWakeWords.Add(1)
	statusDevicesMutex.Lock()
	defer statusDevicesMutex.Unlock()
	if record, exists := statusDevices["device:"+name]; exists {
		record.lastWake = time.Now()
	}
}

// The counters shown under "Since start". They are in-memory only and reset on restart.
var (
	statusWakeWords       atomic.Int64
	statusShortcutMatches atomic.Int64
	statusChatRequests    atomic.Int64
	statusToolCalls       atomic.Int64
	statusTTSReplies      atomic.Int64
	statusErrors          atomic.Int64
)

// dashboardService is one row of the Services table.
type dashboardService struct {
	Name    string
	State   string
	Off     bool
	Key     template.HTML
	Details template.HTML
}

// dashboardBackend is one row of the Chat backends table.
type dashboardBackend struct {
	Name    string
	Type    string
	Model   string
	ToolsOn bool
	Key     template.HTML
	UsedBy  string
}

// dashboardDevice is one row of the Devices table.
type dashboardDevice struct {
	Name           string
	Connected      bool
	Address        string
	Backend        string
	ConnectedSince string
	LastWake       string
}

// dashboardData is everything the status page template renders.
type dashboardData struct {
	Uptime          string
	StartedAt       string
	RecordingMode   bool
	Services        []dashboardService
	Backends        []dashboardBackend
	Devices         []dashboardDevice
	WakeWords       int64
	ShortcutMatches int64
	ChatRequests    int64
	ToolCalls       int64
	TTSReplies      int64
	Errors          int64
}

// codeSpan renders text inside a monospace code element, escaping it first. Everything
// built as template.HTML for the dashboard goes through this or HTMLEscapeString so a
// device name, path or model containing markup cannot inject it into the page.
func codeSpan(text string) template.HTML {
	return template.HTML("<code>" + template.HTMLEscapeString(text) + "</code>")
}

// dashboardSecretKey renders the Key column for a secret: only whether it is set and the
// name of its environment variable, never the value.
func dashboardSecretKey(isSet bool, envName string) template.HTML {
	if !isSet {
		return template.HTML("Not set")
	}
	return template.HTML("Set (" + string(codeSpan(envName)) + ")")
}

// formatStatusTime renders a timestamp the way the dashboard shows them, in local time
// to the minute.
func formatStatusTime(value time.Time) string {
	return value.Format("2006-01-02 15:04")
}

// formatUptime renders a duration as the dashboard's compact uptime, for example
// "3 d 4 h 12 min".
func formatUptime(duration time.Duration) string {
	if duration < time.Minute {
		return fmt.Sprintf("%d s", int(duration.Seconds()))
	}
	minutes := int(duration.Minutes())
	if minutes < 60 {
		return fmt.Sprintf("%d min", minutes)
	}
	hours := minutes / 60
	if hours < 24 {
		return fmt.Sprintf("%d h %d min", hours, minutes%60)
	}
	return fmt.Sprintf("%d d %d h %d min", hours/24, hours%24, minutes%60)
}

// dashboardServiceRows builds the Services table rows from the current configuration.
func dashboardServiceRows(settingsValue settings, recordingMode bool) []dashboardService {
	config := activeBackends

	sonioxOn := config.usesSoniox()
	var sonioxDetails template.HTML
	switch {
	case sonioxOn:
		sonioxDetails = template.HTML(fmt.Sprintf("Region %s, voice %s, language %s, speed %.2f",
			template.HTMLEscapeString(statusSonioxRegion),
			template.HTMLEscapeString(statusSonioxVoice),
			template.HTMLEscapeString(settingsValue.SttLanguage),
			settingsValue.TtsSpeed))
	case recordingMode:
		sonioxDetails = template.HTML("Not used in recording mode")
	default:
		sonioxDetails = template.HTML("All devices use Gemini Live")
	}

	var toolBackends []string
	if config != nil {
		for name, backend := range config.Backends {
			if backend.Tools {
				toolBackends = append(toolBackends, name)
			}
		}
	}
	sort.Strings(toolBackends)
	homeToolsOn := len(toolBackends) > 0
	homeToolsDetails := template.HTML("")
	switch {
	case len(toolBackends) == 1:
		homeToolsDetails = template.HTML("Used by backend " + template.HTMLEscapeString(toolBackends[0]))
	case len(toolBackends) > 1:
		homeToolsDetails = template.HTML("Used by backends " + template.HTMLEscapeString(strings.Join(toolBackends, ", ")))
	}

	var liveToolBackends []string
	if config != nil {
		for name, backend := range config.Backends {
			if backend != nil && backend.Live && backend.Tools {
				liveToolBackends = append(liveToolBackends, name)
			}
		}
	}
	sort.Strings(liveToolBackends)
	liveToolsOn := len(liveToolBackends) > 0
	liveToolBackendsDetails := template.HTML("")
	switch {
	case len(liveToolBackends) == 1:
		liveToolBackendsDetails = template.HTML("Used by backend " + template.HTMLEscapeString(liveToolBackends[0]))
	case len(liveToolBackends) > 1:
		liveToolBackendsDetails = template.HTML("Used by backends " + template.HTMLEscapeString(strings.Join(liveToolBackends, ", ")))
	}

	symphonyBaseURL := strings.TrimSpace(os.Getenv("SYMPHONY_BASE_URL"))
	symphonyAPITokenSet := strings.TrimSpace(os.Getenv("SYMPHONY_API_TOKEN")) != ""
	symphonyToolsOn := liveToolsOn && symphonyBaseURL != "" && symphonyAPITokenSet
	symphonyParts := make([]string, 0, 2)
	if symphonyBaseURL != "" {
		symphonyParts = append(symphonyParts, "Base URL "+string(codeSpan(symphonyBaseURL)))
	} else {
		symphonyParts = append(symphonyParts, "Base URL not set")
	}
	if liveToolBackendsDetails != "" {
		symphonyParts = append(symphonyParts, string(liveToolBackendsDetails))
	}
	symphonyDetails := template.HTML(strings.Join(symphonyParts, ", "))

	anthropicAPIKeySet := strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY")) != ""
	claudeOn := liveToolsOn && anthropicAPIKeySet
	claudeModel := strings.TrimSpace(os.Getenv("ANTHROPIC_MODEL"))
	if claudeModel == "" {
		claudeModel = defaultAnthropicModel
	}
	claudeBaseURL := strings.TrimSpace(os.Getenv("ANTHROPIC_BASE_URL"))
	if claudeBaseURL == "" {
		claudeBaseURL = defaultAnthropicBaseURL
	}
	claudeParts := []string{
		"Model " + string(codeSpan(claudeModel)),
		"Base URL " + string(codeSpan(claudeBaseURL)),
	}
	if liveToolBackendsDetails != "" {
		claudeParts = append(claudeParts, string(liveToolBackendsDetails))
	}
	claudeDetails := template.HTML(strings.Join(claudeParts, ", "))

	clockOn := liveToolsOn
	clockDetails := template.HTML("Time zone " + string(codeSpan(serverTimeZone())))

	shortcutsOn := shortcutsFilePath != ""
	shortcutsMutex.RLock()
	shortcutCount := len(shortcuts)
	shortcutsMutex.RUnlock()
	shortcutsDetails := template.HTML("")
	if shortcutsOn {
		label := "shortcuts"
		if shortcutCount == 1 {
			label = "shortcut"
		}
		shortcutsDetails = template.HTML(fmt.Sprintf("%d %s from ", shortcutCount, label) + string(codeSpan(shortcutsFilePath)))
	}

	recordingOn := recordingMode
	recordingDetails := template.HTML("")
	if recordingOn {
		recordingDetails = codeSpan(recordDir)
	}

	discoveryState := "mDNS"
	discoveryDetails := template.HTML(string(codeSpan("DEVICE_HOST")) + " not set")
	if hosts := parseDeviceHosts(os.Getenv("DEVICE_HOST")); len(hosts) > 0 {
		discoveryState = "DEVICE_HOST"
		escapedHosts := make([]string, len(hosts))
		for index, host := range hosts {
			escapedHosts[index] = template.HTMLEscapeString(host)
		}
		discoveryDetails = template.HTML(string(codeSpan("DEVICE_HOST")) + " = " + strings.Join(escapedHosts, ", "))
	}

	return []dashboardService{
		{
			Name:    "Soniox STT and TTS",
			State:   onOffState(sonioxOn),
			Off:     !sonioxOn,
			Key:     dashboardSecretKey(statusSonioxAPIKeySet, "SONIOX_API_KEY"),
			Details: sonioxDetails,
		},
		{
			Name:    "Home tools",
			State:   onOffState(homeToolsOn),
			Off:     !homeToolsOn,
			Key:     dashboardSecretKey(statusHomeCommandURLSet, "HOME_COMMAND_URL"),
			Details: homeToolsDetails,
		},
		{
			Name:    "Symphony tools",
			State:   onOffState(symphonyToolsOn),
			Off:     !symphonyToolsOn,
			Key:     dashboardSecretKey(symphonyAPITokenSet, "SYMPHONY_API_TOKEN"),
			Details: symphonyDetails,
		},
		{
			Name:    "Claude (ask_claude)",
			State:   onOffState(claudeOn),
			Off:     !claudeOn,
			Key:     dashboardSecretKey(anthropicAPIKeySet, "ANTHROPIC_API_KEY"),
			Details: claudeDetails,
		},
		{
			Name:    "Clock (get_current_time)",
			State:   onOffState(clockOn),
			Off:     !clockOn,
			Key:     template.HTML("n/a"),
			Details: clockDetails,
		},
		{
			Name:    "Shortcuts",
			State:   onOffState(shortcutsOn),
			Off:     !shortcutsOn,
			Key:     template.HTML("n/a"),
			Details: shortcutsDetails,
		},
		{
			Name:    "Recording mode",
			State:   onOffState(recordingOn),
			Off:     !recordingOn,
			Key:     template.HTML("n/a"),
			Details: recordingDetails,
		},
		{
			Name:    "Device discovery",
			State:   discoveryState,
			Key:     template.HTML("n/a"),
			Details: discoveryDetails,
		},
	}
}

func onOffState(on bool) string {
	if on {
		return "On"
	}
	return "Off"
}

func serverTimeZone() string {
	location := time.Local
	zoneID := location.String()
	if name := strings.TrimSpace(os.Getenv("TZ")); name != "" {
		if loaded, err := time.LoadLocation(name); err == nil {
			location = loaded
			zoneID = loaded.String()
		}
	}
	if zoneID == "" || zoneID == "Local" {
		zoneName, _ := time.Now().In(location).Zone()
		zoneID = zoneName
	}
	return zoneID
}

// dashboardBackendRows lists the loaded backends, default first and the rest sorted by
// name, with the device names from the backends file's devices map that use each one.
func dashboardBackendRows(config *backendsConfig) []dashboardBackend {
	if config == nil {
		return nil
	}
	names := make([]string, 0, len(config.Backends))
	for name := range config.Backends {
		names = append(names, name)
	}
	sort.Strings(names)

	ordered := make([]string, 0, len(names))
	if config.Default != nil {
		ordered = append(ordered, config.Default.Name)
	}
	for _, name := range names {
		if config.Default != nil && name == config.Default.Name {
			continue
		}
		ordered = append(ordered, name)
	}

	rows := make([]dashboardBackend, 0, len(ordered))
	for _, name := range ordered {
		backend := config.Backends[name]
		if backend == nil {
			continue
		}
		backendType := "Chat Completions"
		if backend.Live {
			backendType = "Gemini Live, default voice"
			if backend.Voice != "" {
				backendType = "Gemini Live, voice " + backend.Voice
			}
		}
		var key template.HTML
		if backend.APIKeyEnv != "" {
			key = template.HTML("Set (" + string(codeSpan(backend.APIKeyEnv)) + ")")
		} else {
			key = template.HTML("Set (in backends file)")
		}
		usedBy := make([]string, 0, 1+len(config.Devices))
		if config.Default == backend {
			usedBy = append(usedBy, "Default")
		}
		var deviceNames []string
		for deviceName, deviceBackend := range config.Devices {
			if deviceBackend == backend {
				deviceNames = append(deviceNames, deviceName)
			}
		}
		sort.Strings(deviceNames)
		usedBy = append(usedBy, deviceNames...)
		rows = append(rows, dashboardBackend{
			Name:    backend.Name,
			Type:    backendType,
			Model:   backend.Model,
			ToolsOn: backend.Tools,
			Key:     key,
			UsedBy:  strings.Join(usedBy, ", "),
		})
	}
	return rows
}

// dashboardDeviceRows snapshots the device registry, ordered by device name with
// unnamed configured hosts ordered by address.
func dashboardDeviceRows() []dashboardDevice {
	statusDevicesMutex.Lock()
	records := make([]statusDeviceRecord, 0, len(statusDevices))
	for _, record := range statusDevices {
		records = append(records, *record)
	}
	statusDevicesMutex.Unlock()

	sort.Slice(records, func(left int, right int) bool {
		leftSort := records[left].name
		if leftSort == "" {
			leftSort = records[left].address
		}
		rightSort := records[right].name
		if rightSort == "" {
			rightSort = records[right].address
		}
		if leftSort != rightSort {
			return leftSort < rightSort
		}
		return records[left].address < records[right].address
	})

	rows := make([]dashboardDevice, 0, len(records))
	for _, record := range records {
		connectedSince := ""
		if record.connected {
			connectedSince = formatStatusTime(record.connectedSince)
		} else if !record.lostAt.IsZero() {
			connectedSince = "Lost " + formatStatusTime(record.lostAt)
		}
		lastWake := ""
		if !record.lastWake.IsZero() {
			lastWake = formatStatusTime(record.lastWake)
		}
		rows = append(rows, dashboardDevice{
			Name:           record.name,
			Connected:      record.connected,
			Address:        record.address,
			Backend:        record.backendName,
			ConnectedSince: connectedSince,
			LastWake:       lastWake,
		})
	}
	return rows
}

// buildDashboardData collects the current configuration, device state and counters for
// one render of the status page.
func buildDashboardData() dashboardData {
	settingsMutex.RLock()
	settingsValue := currentSettings
	settingsMutex.RUnlock()

	recordingMode := recordDir != ""
	return dashboardData{
		Uptime:          formatUptime(time.Since(processStartTime)),
		StartedAt:       formatStatusTime(processStartTime),
		RecordingMode:   recordingMode,
		Services:        dashboardServiceRows(settingsValue, recordingMode),
		Backends:        dashboardBackendRows(activeBackends),
		Devices:         dashboardDeviceRows(),
		WakeWords:       statusWakeWords.Load(),
		ShortcutMatches: statusShortcutMatches.Load(),
		ChatRequests:    statusChatRequests.Load(),
		ToolCalls:       statusToolCalls.Load(),
		TTSReplies:      statusTTSReplies.Load(),
		Errors:          statusErrors.Load(),
	}
}

var statusTemplate = template.Must(template.New("status").Parse(statusPageTemplate))

// statusPageTemplate is the read-only status dashboard. It has no scripts so it renders
// with JavaScript disabled and refreshes itself with the meta refresh. The stylesheet
// from the approved mockup is embedded so the page is a single response.
const statusPageTemplate = `<!doctype html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><meta http-equiv="refresh" content="10"><title>havpe-server</title><style>
body{font:14px/1.45 system-ui,-apple-system,"Segoe UI",sans-serif;color:#1d1d1f;background:#fff;margin:24px 32px;max-width:900px}
h1{font-size:20px;margin:0 0 2px}
.sub{color:#666;margin:0 0 20px}
h2{font-size:15px;margin:24px 0 6px;padding-bottom:4px;border-bottom:1px solid #ddd}
table{border-collapse:collapse;width:100%}
th,td{text-align:left;padding:5px 12px 5px 0;vertical-align:top}
th{font-weight:600;color:#555;font-size:13px}
tr+tr td{border-top:1px solid #f0f0f0}
.off{color:#888}
.bad{color:#b3261e;font-weight:600}
.num{font-variant-numeric:tabular-nums;text-align:right;padding-right:24px}
code{font:13px ui-monospace,monospace}
.metrics{width:auto}.metrics td:first-child{width:200px}
</style></head><body>
<h1>havpe-server</h1>
<p class="sub">Up {{.Uptime}}, since {{.StartedAt}}. Page refreshes every 10 s.</p>

<h2>Services</h2>
<table>
<tr><th>Service</th><th>State</th><th>Key or secret</th><th>Details</th></tr>
{{- range .Services}}
<tr><td>{{.Name}}</td><td{{if .Off}} class="off"{{end}}>{{.State}}</td><td>{{.Key}}</td><td>{{.Details}}</td></tr>
{{- end}}
</table>

<h2>Chat backends</h2>
{{- if .RecordingMode}}
<p>None. Backends are not loaded in recording mode.</p>
{{- else}}
<table>
<tr><th>Backend</th><th>Type</th><th>Model</th><th>Tools</th><th>Key</th><th>Used by</th></tr>
{{- range .Backends}}
<tr><td>{{.Name}}</td><td>{{.Type}}</td><td><code>{{.Model}}</code></td><td{{if not .ToolsOn}} class="off"{{end}}>{{if .ToolsOn}}On{{else}}Off{{end}}</td><td>{{.Key}}</td><td>{{.UsedBy}}</td></tr>
{{- end}}
</table>
{{- end}}

<h2>Devices</h2>
{{- if .Devices}}
<table>
<tr><th>Device</th><th>State</th><th>Address</th><th>Backend</th><th>Connected since</th><th>Last wake</th></tr>
{{- range .Devices}}
<tr><td>{{.Name}}</td><td{{if not .Connected}} class="bad"{{end}}>{{if .Connected}}Connected{{else}}Disconnected{{end}}</td><td><code>{{.Address}}</code></td><td>{{.Backend}}</td><td>{{.ConnectedSince}}</td><td>{{.LastWake}}</td></tr>
{{- end}}
</table>
{{- else}}
<p>No devices found yet.</p>
{{- end}}

<h2>Since start</h2>
<table class="metrics">
<tr><td>Wake words</td><td class="num">{{.WakeWords}}</td></tr>
<tr><td>Shortcut matches</td><td class="num">{{.ShortcutMatches}}</td></tr>
<tr><td>Chat requests</td><td class="num">{{.ChatRequests}}</td></tr>
<tr><td>Tool calls</td><td class="num">{{.ToolCalls}}</td></tr>
<tr><td>TTS replies</td><td class="num">{{.TTSReplies}}</td></tr>
<tr><td>Errors</td><td class="num">{{.Errors}}</td></tr>
</table>
</body></html>
`

// handleStatus serves the read-only status dashboard at GET /. Other paths fall through
// to 404 because the "/" pattern in net/http's ServeMux matches every unmatched path.
func handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	if !requireAuth(w, r) {
		return
	}
	var buffer bytes.Buffer
	if err := statusTemplate.Execute(&buffer, buildDashboardData()); err != nil {
		log.Printf("render status page: %v", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodHead {
		return
	}
	if _, err := w.Write(buffer.Bytes()); err != nil {
		log.Printf("write status page: %v", err)
	}
}
