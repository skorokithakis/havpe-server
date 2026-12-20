package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const defaultHomeCommandCatalogueURL = "http://127.0.0.1:27535/api/commands"

// The catalogue is fetched once at startup from the local brain2 web service. A
// short timeout keeps an absent or hung service from delaying startup for long.
const homeCommandCatalogueTimeout = 2 * time.Second

// Redirects are not followed because the catalogue URL is configured to point at
// a read-only endpoint; a 3xx response must not send the server somewhere else.
var homeCommandCatalogueClient = &http.Client{
	Timeout: homeCommandCatalogueTimeout,
	CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// homeCatalogue is the shared read-only catalogue loaded at startup. It is nil when
// the catalogue could not be loaded or contained no usable commands, which keeps
// home commands disabled without stopping the server from starting.
var homeCatalogue *commandCatalogue

const (
	formRoomLightPower              = "<room> light on|off"
	formRoomLightBrightness         = "<room> light brightness 0..100"
	formRoomLightColor              = "<room> light color RRGGBB"
	formLivingRoomCeilingPower      = "living room ceiling on|off"
	formLivingRoomCeilingBrightness = "living room ceiling brightness 0..100"
	formLivingRoomCeilingColor      = "living room ceiling color RRGGBB"
	formAllLightsPower              = "all lights on|off"
	formChristmasTreePower          = "christmas tree on|off"
	formTVPower                     = "tv on|off"
	formPrinterPower                = "printer on|off"
	formVacuumAction                = "vacuum start|dock"
	formComputerWake                = "computer wake"
	formGlobalAutomation            = "automation on|off"
	formRoomAutomation              = "<room> automation on|off"
	formGoodnight                   = "goodnight"
)

// recognisedCatalogueActions is the single list of standard brain2 command forms this
// server supports and the actions allowed for each. Anything else the endpoint
// advertises is ignored so new or legacy brain2 forms never reach the model. Printer
// off is deliberately omitted: brain2 needs two off commands within 15 seconds, so a
// single spoken off would only arm the printer without turning it off.
var recognisedCatalogueActions = map[string][]string{
	formRoomLightPower:              {"on", "off"},
	formRoomLightBrightness:         {"brightness"},
	formRoomLightColor:              {"color"},
	formLivingRoomCeilingPower:      {"on", "off"},
	formLivingRoomCeilingBrightness: {"brightness"},
	formLivingRoomCeilingColor:      {"color"},
	formAllLightsPower:              {"on", "off"},
	formChristmasTreePower:          {"on", "off"},
	formTVPower:                     {"on", "off"},
	formPrinterPower:                {"on"},
	formVacuumAction:                {"start", "dock"},
	formComputerWake:                {"wake"},
	formGlobalAutomation:            {"on", "off"},
	formRoomAutomation:              {"on", "off"},
	formGoodnight:                   {"goodnight"},
}

type commandCatalogue struct {
	Commands []catalogueCommand
}

func (catalogue *commandCatalogue) command(form string) (catalogueCommand, bool) {
	if catalogue == nil {
		return catalogueCommand{}, false
	}
	for _, command := range catalogue.Commands {
		if command.Command == form {
			return command, true
		}
	}
	return catalogueCommand{}, false
}

type catalogueCommand struct {
	Command string           `json:"command"`
	Target  string           `json:"target"`
	Targets []string         `json:"targets"`
	Actions []string         `json:"actions"`
	Values  *catalogueValues `json:"values"`
}

type catalogueValues struct {
	Room       []string             `json:"room"`
	State      []string             `json:"state"`
	Action     []string             `json:"action"`
	Brightness *catalogueBrightness `json:"brightness"`
	Color      string               `json:"color"`
}

type catalogueBrightness struct {
	Minimum int `json:"minimum"`
	Maximum int `json:"maximum"`
}

func loadHomeCommandCatalogue(catalogueURL string) (*commandCatalogue, error) {
	parsedURL, err := url.Parse(catalogueURL)
	if err != nil || parsedURL.User != nil {
		return nil, fmt.Errorf("invalid catalogue URL")
	}
	request, err := http.NewRequest(http.MethodGet, catalogueURL, nil)
	if err != nil {
		return nil, fmt.Errorf("invalid catalogue URL")
	}
	response, err := homeCommandCatalogueClient.Do(request)
	if err != nil {
		// The underlying URL can contain credentials or a private path, so errors
		// never echo it; callers log only the transport cause.
		var urlError *url.Error
		if errors.As(err, &urlError) {
			err = urlError.Err
		}
		return nil, fmt.Errorf("fetch catalogue: %w", err)
	}
	defer response.Body.Close()

	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("catalogue returned status %d", response.StatusCode)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return nil, fmt.Errorf("read catalogue: %w", err)
	}
	return parseHomeCommandCatalogue(body)
}

func parseHomeCommandCatalogue(body []byte) (*commandCatalogue, error) {
	var payload struct {
		Commands []catalogueCommand `json:"commands"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("parse catalogue: %w", err)
	}

	commands := make([]catalogueCommand, 0, len(payload.Commands))
	for _, raw := range payload.Commands {
		command, usable, err := normaliseCatalogueCommand(raw)
		if err != nil {
			return nil, err
		}
		if usable {
			commands = append(commands, command)
		}
	}
	if len(commands) == 0 {
		return nil, fmt.Errorf("catalogue has no usable commands")
	}
	return &commandCatalogue{Commands: commands}, nil
}

func normaliseCatalogueCommand(raw catalogueCommand) (catalogueCommand, bool, error) {
	allowedActions, known := recognisedCatalogueActions[raw.Command]
	if !known {
		return catalogueCommand{}, false, nil
	}
	if strings.TrimSpace(raw.Target) == "" || raw.Targets == nil || raw.Actions == nil || raw.Values == nil {
		return catalogueCommand{}, false, fmt.Errorf("form %q is incomplete", raw.Command)
	}
	targets, err := cleanCatalogueStrings(raw.Targets)
	if err != nil {
		return catalogueCommand{}, false, fmt.Errorf("form %q targets: %w", raw.Command, err)
	}
	rawActions, err := cleanCatalogueStrings(raw.Actions)
	if err != nil {
		return catalogueCommand{}, false, fmt.Errorf("form %q actions: %w", raw.Command, err)
	}
	expectedActions := allowedActions
	if raw.Command == formPrinterPower {
		expectedActions = []string{"on", "off"}
	}
	if !sameCatalogueStrings(rawActions, expectedActions) {
		return catalogueCommand{}, false, fmt.Errorf("form %q has inconsistent actions", raw.Command)
	}
	actions := filterCatalogueStrings(expectedActions, allowedActions)

	if err := normaliseCatalogueValues(raw.Command, raw.Values, targets, actions); err != nil {
		return catalogueCommand{}, false, err
	}
	if len(targets) == 0 {
		return catalogueCommand{}, false, nil
	}

	raw.Targets = targets
	raw.Actions = actions
	return raw, true, nil
}

func isRoomCatalogueForm(form string) bool {
	return strings.Contains(form, "<room>")
}

func isDevicePowerCatalogueForm(form string) bool {
	return form == formChristmasTreePower || form == formTVPower || form == formPrinterPower
}

func normaliseCatalogueValues(form string, raw *catalogueValues, targets []string, actions []string) error {
	if isRoomCatalogueForm(form) {
		if raw.Room == nil {
			return fmt.Errorf("form %q values: room is required", form)
		}
		rooms, err := cleanCatalogueStrings(raw.Room)
		if err != nil {
			return fmt.Errorf("form %q values: room: %w", form, err)
		}
		if !sameCatalogueStrings(rooms, targets) {
			return fmt.Errorf("form %q values: rooms do not match targets", form)
		}
		raw.Room = rooms
	} else if raw.Room != nil {
		return fmt.Errorf("form %q values: unexpected room values", form)
	}

	expectsState := strings.Contains(form, "on|off") && !isDevicePowerCatalogueForm(form)
	expectsAction := form == formVacuumAction
	expectsBrightness := strings.Contains(form, "brightness")
	expectsColor := strings.Contains(form, "RRGGBB")

	switch {
	case expectsBrightness:
		if raw.Brightness == nil || raw.Brightness.Minimum != 0 || raw.Brightness.Maximum != 100 {
			return fmt.Errorf("form %q values: brightness range must be 0..100", form)
		}
	case expectsColor:
		if raw.Color != "RRGGBB" {
			return fmt.Errorf("form %q values: color must be RRGGBB", form)
		}
	case expectsAction:
		actionValues, err := normaliseCatalogueActions(raw.Action, actions, form)
		if err != nil {
			return err
		}
		raw.Action = actionValues
	case expectsState:
		states, err := normaliseCatalogueActions(raw.State, actions, form)
		if err != nil {
			return err
		}
		raw.State = states
	}
	if !expectsState && raw.State != nil {
		return fmt.Errorf("form %q values: unexpected state values", form)
	}
	if !expectsAction && raw.Action != nil {
		return fmt.Errorf("form %q values: unexpected action values", form)
	}
	if !expectsBrightness && raw.Brightness != nil {
		return fmt.Errorf("form %q values: unexpected brightness values", form)
	}
	if !expectsColor && raw.Color != "" {
		return fmt.Errorf("form %q values: unexpected color values", form)
	}
	return nil
}

func normaliseCatalogueActions(raw []string, actions []string, form string) ([]string, error) {
	if raw == nil {
		return nil, fmt.Errorf("form %q values: action list is required", form)
	}
	cleaned, err := cleanCatalogueStrings(raw)
	if err != nil {
		return nil, fmt.Errorf("form %q values: %w", form, err)
	}
	if !sameCatalogueStrings(cleaned, actions) {
		return nil, fmt.Errorf("form %q values: actions do not match", form)
	}
	return cleaned, nil
}

func cleanCatalogueStrings(values []string) ([]string, error) {
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			return nil, fmt.Errorf("contains an empty value")
		}
	}
	return values, nil
}

func filterCatalogueStrings(values []string, allowed []string) []string {
	filtered := make([]string, 0, len(values))
	for _, value := range values {
		if stringInSlice(value, allowed) {
			filtered = append(filtered, value)
		}
	}
	return filtered
}

func stringInSlice(value string, candidates []string) bool {
	for _, candidate := range candidates {
		if value == candidate {
			return true
		}
	}
	return false
}

func sameCatalogueStrings(left []string, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	counts := make(map[string]int, len(left))
	for _, value := range left {
		counts[value]++
	}
	for _, value := range right {
		counts[value]--
		if counts[value] < 0 {
			return false
		}
	}
	return true
}
