package hubclient

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// blockingRoundTripFunc reports when a request entered the embedded transport.
type blockingTransport struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	b.once.Do(func() { close(b.entered) })
	select {
	case <-b.release:
	case <-request.Context().Done():
		return nil, request.Context().Err()
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader(`{"version":1}`)),
		Header:     make(http.Header),
		Request:    request,
	}, nil
}

// The embedded node's own client reports Timeout 0. Handing that straight to a
// control request discarded the caller's 15s/30s bound, so one half-open tailnet
// path could hang the Runner forever. hubHTTP must derive a client that keeps
// the tsnet transport but carries the caller's timeout.
func TestEmbeddedTransportInheritsCallerTimeout(t *testing.T) {
	embedded := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("fixture transport must not be dialed")
	})}
	UseEmbeddedTransport(embedded)
	t.Cleanup(func() { UseEmbeddedTransport(nil) })

	if got := hubHTTP(controlClient).Timeout; got != controlClient.Timeout {
		t.Fatalf("control timeout = %v, want %v", got, controlClient.Timeout)
	}
	if got := hubHTTP(&http.Client{Timeout: 30 * time.Second}).Timeout; got != 30*time.Second {
		t.Fatalf("explicit timeout = %v, want 30s", got)
	}
	if got := hubHTTP(&http.Client{}).Timeout; got != defaultEmbeddedTimeout {
		t.Fatalf("default timeout = %v, want %v", got, defaultEmbeddedTimeout)
	}
	// The bulk blob client deliberately has no client timeout: its transfer
	// context bounds each request and a whole-object download may exceed 30s.
	if got := hubHTTP(blobTransferClient).Timeout; got != 0 {
		t.Fatalf("blob transfer timeout = %v, want none", got)
	}
	// The embedded transport is preserved so dials still use the tailnet node.
	if _, err := hubHTTP(controlClient).Get("https://embedded.example.ts.net/healthz"); err == nil || !strings.Contains(err.Error(), "fixture transport") {
		t.Fatalf("derived client did not use the embedded transport: %v", err)
	}
}

// ProtocolSnapshot used to hold snapshotMu across the HTTP request. A half-open
// connection then blocked every other snapshot caller in the Runner. The cache
// lock must only cover reading/writing the cached etag and body.
func TestProtocolSnapshotDoesNotHoldCacheLockDuringRequest(t *testing.T) {
	transport := &blockingTransport{entered: make(chan struct{}), release: make(chan struct{})}
	UseEmbeddedTransport(&http.Client{Transport: transport})
	t.Cleanup(func() { UseEmbeddedTransport(nil) })

	control := &ControlClient{HubURL: "https://embedded.example.ts.net"}
	done := make(chan error, 1)
	go func() {
		_, err := control.ProtocolSnapshot(context.Background(), "ard_fixture")
		done <- err
	}()
	select {
	case <-transport.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("snapshot request never reached the embedded transport")
	}
	// If the cache lock were held across the network request this would block.
	locked := make(chan struct{})
	go func() {
		control.snapshotMu.Lock()
		control.snapshotMu.Unlock()
		close(locked)
	}()
	select {
	case <-locked:
	case <-time.After(time.Second):
		t.Fatal("snapshotMu was held across the network request")
	}
	close(transport.release)
	if err := <-done; err != nil {
		t.Fatalf("snapshot: %v", err)
	}
}
