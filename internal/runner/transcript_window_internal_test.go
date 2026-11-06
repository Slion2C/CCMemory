package runner

import (
	"context"
	"errors"
	"os"
	"testing"

	"agentrepo/internal/sessions/lineage"
)

// An empty Dir must not resolve the anchor directory against the working directory.
func TestReadObservedWindowRefusesEmptyDirWithoutCacheInWorkingDirectory(t *testing.T) {
	p, item := observedFixture(t, "{\"text\":\"one\"}\n")
	p.Dir = ""
	if _, err := p.readObservedWindow(context.Background(), item, "copy", lineage.EmptyHead()); err == nil {
		t.Fatal("read without a runner directory was accepted")
	}
	if _, err := os.Stat("runner"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cache directory created under the package directory: %v", err)
	}
}
