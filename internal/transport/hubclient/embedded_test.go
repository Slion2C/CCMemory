package hubclient

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/coder/websocket"
)

// roundTripFunc stands in for the embedded node's dialer.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

func TestEmbeddedTransportCarriesHubRequests(t *testing.T) {
	var seen []string
	client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
		seen = append(seen, request.Method+" "+request.URL.Path)
		body := "{}"
		if strings.HasSuffix(request.URL.Path, "/api/hub/devices/pair") {
			body = `{"deviceToken":"ard_fixture"}`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     make(http.Header),
			Request:    request,
		}, nil
	})}
	UseEmbeddedTransport(client)
	t.Cleanup(func() { UseEmbeddedTransport(nil) })

	control := &ControlClient{HubURL: "https://embedded.example.ts.net"}
	if _, err := control.ProtocolSnapshot(context.Background(), "ard_fixture"); err != nil {
		t.Fatalf("protocol snapshot through the embedded transport: %v", err)
	}
	if len(seen) == 0 {
		t.Fatal("the embedded transport was never used for a Hub request")
	}
	for _, call := range seen {
		if !strings.Contains(call, " /api/hub/") {
			t.Fatalf("unexpected request %q", call)
		}
	}
}

func TestEmbeddedTransportAppliesToWebSocketDialOptions(t *testing.T) {
	client := &http.Client{}
	UseEmbeddedTransport(client)
	t.Cleanup(func() { UseEmbeddedTransport(nil) })

	options := hubWebSocket(&websocket.DialOptions{})
	if options.HTTPClient != client {
		t.Fatal("Hub WebSocket dials must use the embedded transport")
	}
	// An explicit client must not be overwritten.
	explicit := &http.Client{}
	provided := hubWebSocket(&websocket.DialOptions{HTTPClient: explicit})
	if provided.HTTPClient != explicit {
		t.Fatal("an explicitly provided WebSocket client must be preserved")
	}
}

func TestEmbeddedTransportRestoresDefaults(t *testing.T) {
	UseEmbeddedTransport(&http.Client{})
	UseEmbeddedTransport(nil)
	fallback := &http.Client{}
	if hubHTTP(fallback) != fallback {
		t.Fatal("clearing the embedded transport must restore the package default")
	}
}
