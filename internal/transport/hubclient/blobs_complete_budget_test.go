package hubclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestBlobCompletionRetryChargesEveryRequestBody(t *testing.T) {
	hub := &blobHub{sha: strings.Repeat("a", 64), failComplete: 1}
	srv := httptest.NewServer(hub)
	defer srv.Close()
	var charged []int64
	client := &BlobClient{HubURL: srv.URL, Token: "t", OnSend: func(n int64) error {
		charged = append(charged, n)
		return nil
	}}
	// Completion is replayed by the durable caller, not an unmetered internal
	// retry. The first HTTP attempt fails and the second returns the real digest.
	if err := client.complete(context.Background(), "u1", hub.sha); err == nil {
		t.Fatal("the first completion should receive the simulated 503")
	}
	if err := client.complete(context.Background(), "u1", hub.sha); err != nil {
		t.Fatal(err)
	}
	wire := hub.wireAttempts()
	if len(wire) != 2 || len(charged) != 2 {
		t.Fatalf("two completion attempts must have two charges: wire=%d charges=%v", len(wire), charged)
	}
	for i, attempt := range wire {
		if attempt.method != http.MethodPost || !strings.HasSuffix(attempt.path, "/complete") || string(attempt.body) != "{}" || charged[i] != 2 {
			t.Fatalf("completion %d was not charged by its actual body: %+v charges=%v", i, attempt, charged)
		}
	}
}

func TestBlobCompletionBudgetRefusalDoesNotSendCompletion(t *testing.T) {
	hub := &blobHub{}
	srv := httptest.NewServer(hub)
	defer srv.Close()
	path := writeBlob(t, strings.Repeat("payload", 16))
	var charged []int64
	client := &BlobClient{HubURL: srv.URL, Token: "t", OnSend: func(n int64) error {
		charged = append(charged, n)
		if n == 2 { // Only the final {} body has this size in this fixture.
			return errBudgetForTest
		}
		return nil
	}}
	_, err := client.Upload(context.Background(), path, BlobMeta{Project: "p", SessionKey: "k", Kind: "event-delta-scope"})
	if !errors.Is(err, errBudgetForTest) {
		t.Fatalf("completion must preserve the budget refusal: %v", err)
	}
	wire := hub.wireAttempts()
	if len(wire) != 2 || len(charged) != 3 || charged[2] != 2 {
		t.Fatalf("expected init + part on wire and refused completion charge: wire=%d charges=%v", len(wire), charged)
	}
	for _, attempt := range wire {
		if strings.HasSuffix(attempt.path, "/complete") {
			t.Fatal("completion reached the Hub after its budget was refused")
		}
	}
}
