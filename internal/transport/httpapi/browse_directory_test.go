package httpapi

import (
	"context"
	"testing"
	"time"

	"agentrepo/internal/devices"
)

func TestBrowseRunnerDirectoryRoundTripAndDeviceBinding(t *testing.T) {
	server := &Server{}
	commands := make(chan devices.Presence, 1)
	server.registerPromptCommands("dev-a", commands)
	defer server.unregisterPromptCommands("dev-a", commands)

	go func() {
		frame := <-commands
		if frame.Type != "directory.list" || frame.BrowseDirectory == nil {
			return
		}
		// Another device trying to forge the RequestID must be ignored.
		server.resolveBrowseDirectory(devices.BrowseDirectory{
			RequestID: frame.BrowseDirectory.RequestID,
			Path:      "/forged",
		}, "dev-evil")
		// Authentic device resolves the waiter.
		server.resolveBrowseDirectory(devices.BrowseDirectory{
			RequestID: frame.BrowseDirectory.RequestID,
			Path:      "/work/demo",
			Parent:    "/work",
			Roots:     []string{"/"},
			Entries:   []devices.DirectoryEntry{{Name: "sub", Path: "/work/demo/sub", IsGit: true}},
		}, "dev-a")
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	got, err := server.browseRunnerDirectory(ctx, "dev-a", "/work/demo")
	if err != nil {
		t.Fatalf("browseRunnerDirectory: %v", err)
	}
	if got.Path != "/work/demo" || len(got.Entries) != 1 || !got.Entries[0].IsGit {
		t.Fatalf("unexpected browse result: %+v", got)
	}
}
