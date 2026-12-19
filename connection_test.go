package main

import (
	"bufio"
	"net"
	"strings"
	"testing"
	"time"

	"havpe-server/api"
)

// serveFakeDevice answers the ESPHome handshake at one end of a pipe under the given
// device name and then stays connected until the other end closes. It returns the end
// handleConnection talks to.
func serveFakeDevice(t *testing.T, name string) net.Conn {
	t.Helper()
	return serveFakeDeviceWithFeatures(t, name, 0)
}

// serveFakeDeviceWithFeatures is serveFakeDevice with voice assistant feature flags
// reported in DeviceInfoResponse.
func serveFakeDeviceWithFeatures(t *testing.T, name string, featureFlags uint32) net.Conn {
	t.Helper()
	client, device := net.Pipe()
	t.Cleanup(func() { device.Close() })
	go func() {
		defer device.Close()
		reader := bufio.NewReader(device)
		for {
			messageType, _, err := ReadFrame(reader)
			if err != nil {
				return
			}
			switch messageType {
			case messageTypeHelloRequest:
				sendMessage(device, messageTypeHelloResponse, &api.HelloResponse{Name: name})
			case messageTypeDeviceInfoRequest:
				sendMessage(device, messageTypeDeviceInfoResponse, &api.DeviceInfoResponse{Name: name, VoiceAssistantFeatureFlags: featureFlags})
			case messageTypeListEntitiesRequest:
				sendMessage(device, messageTypeListEntitiesDoneResponse, &api.ListEntitiesDoneResponse{})
			case messageTypePingRequest:
				sendMessage(device, messageTypePingResponse, &api.PingResponse{})
			}
		}
	}()
	return client
}

// runConnection runs handleConnection on conn until it ends. It reports the moment the
// handshake completes on connected, and the result of the connection on done.
func runConnection(conn net.Conn) (connected chan struct{}, done chan error) {
	connected = make(chan struct{}, 1)
	done = make(chan error, 1)
	go func() {
		done <- handleConnection(conn, "127.0.0.1", "127.0.0.1", func() { connected <- struct{}{} })
	}()
	return connected, done
}

// waitConnected fails the test if the handshake does not complete within a few seconds.
func waitConnected(t *testing.T, connected chan struct{}) {
	t.Helper()
	select {
	case <-connected:
	case <-time.After(5 * time.Second):
		t.Fatal("the handshake did not complete")
	}
}

// TestHandleConnection_refusesDuplicateLiveName verifies that a second connection
// reporting the name of a device that is already connected is refused, that the refusal
// leaves the first connection's hold on the name intact, and that the name becomes
// available again once the connection holding it ends.
func TestHandleConnection_refusesDuplicateLiveName(t *testing.T) {
	first := serveFakeDevice(t, "kitchen")
	firstConnected, firstDone := runConnection(first)
	waitConnected(t, firstConnected)

	second := serveFakeDevice(t, "kitchen")
	err := handleConnection(second, "127.0.0.1", "127.0.0.1", nil)
	if err == nil || !strings.Contains(err.Error(), "already connected") {
		t.Fatalf("a connection with a live device name should be refused, got error %v", err)
	}
	second.Close()

	// The refused connection must not have released the name on its way out: a third
	// connection with the same name is refused while the first one is still connected.
	third := serveFakeDevice(t, "kitchen")
	err = handleConnection(third, "127.0.0.1", "127.0.0.1", nil)
	if err == nil || !strings.Contains(err.Error(), "already connected") {
		t.Fatalf("the first connection should still hold the device name, got error %v", err)
	}
	third.Close()

	// End the first connection and wait for handleConnection to return, which is when
	// the name is released.
	first.Close()
	<-firstDone
	firstAgain := serveFakeDevice(t, "kitchen")
	fourthConnected, fourthDone := runConnection(firstAgain)
	waitConnected(t, fourthConnected)
	firstAgain.Close()
	<-fourthDone
}

// TestHandleConnection_refusesEmptyName verifies that a device reporting an empty name
// in its HelloResponse is not connected, since the name keys its TTS replies.
func TestHandleConnection_refusesEmptyName(t *testing.T) {
	err := handleConnection(serveFakeDevice(t, ""), "127.0.0.1", "127.0.0.1", nil)
	if err == nil || !strings.Contains(err.Error(), "empty name") {
		t.Fatalf("a device with an empty name should be refused, got error %v", err)
	}
}

// TestParseDeviceHosts verifies the DEVICE_HOST list format: comma separated, spaces
// around entries ignored, empty entries dropped, and a host listed twice connecting once.
func TestParseDeviceHosts(t *testing.T) {
	tests := []struct {
		raw  string
		want []string
	}{
		{raw: "", want: nil},
		{raw: " , ,", want: nil},
		{raw: "voice.local", want: []string{"voice.local"}},
		{raw: " voice.local ,192.168.1.20,,other.local, voice.local", want: []string{"voice.local", "192.168.1.20", "other.local"}},
	}
	for _, test := range tests {
		got := parseDeviceHosts(test.raw)
		if len(got) != len(test.want) {
			t.Errorf("parseDeviceHosts(%q): got %v, want %v", test.raw, got, test.want)
			continue
		}
		for i := range got {
			if got[i] != test.want[i] {
				t.Errorf("parseDeviceHosts(%q)[%d]: got %q, want %q", test.raw, i, got[i], test.want[i])
			}
		}
	}
}
