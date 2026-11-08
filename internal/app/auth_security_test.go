package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// Source-only regression: the implementation session did not execute this test.
func TestUntrustedHTTPSOriginIsRejectedBeforeCreatingOrMigratingData(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "must-not-be-created")
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // A regression must not leave this test waiting on a running server.
	err := Run(ctx, Config{Kind: Hub, DataDir: directory, HubConfig: HubConfig{PublicOrigins: []string{"https://hub.example.test"}}})
	if err == nil {
		t.Fatal("HTTPS deployment did not require explicit same-host Serve trust")
	}
	if _, err := os.Stat(directory); !os.IsNotExist(err) {
		t.Fatal("invalid proxy configuration touched the data directory")
	}
}
