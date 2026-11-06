package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/contentfs"
)

// Evidence labels never replace object validation, even when native proof is optional.
func TestIndependentVerifierChecksNativePackageWithoutResumeEvidence(t *testing.T) {
	item, _ := newCaptureClaude(t)
	dir := t.TempDir()
	copy := lineage.Copy{ID: "copy-review", NativeKey: item.Key, HomeID: item.Home}
	p := runnerProtocol(Config{DataDir: dir}, fixedSource{items: []sessions.Session{item}}, nil, nil,
		map[string]sessions.TranscriptAdapter{claude.Agent: claude.Transcript{}})
	cp, err := p.Capture(context.Background(), runner.ProtocolReceipt{Copy: copy}, "live")
	if err != nil {
		t.Fatal(err)
	}
	if cp.Recoverability != "partial" {
		t.Fatal("fixture must have no native resume evidence")
	}
	for _, digest := range append([]string{cp.Manifest}, cp.Objects...) {
		raw, err := os.ReadFile(filepath.Join(dir, "runner", "checkpoint-objects", digest))
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(contentfs.ObjectsDir(dir), digest[:2], digest)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cp.Recoverability = "verified"
	if err := protocolCheckpointVerifier(dir)(context.Background(), copy, cp); err != nil {
		t.Fatalf("valid native package was rejected: %v", err)
	}
	cp.Manifest = strings.Repeat("f", 64)
	if err := protocolCheckpointVerifier(dir)(context.Background(), copy, cp); err == nil {
		t.Fatal("a label with a missing native manifest was accepted")
	}
}
