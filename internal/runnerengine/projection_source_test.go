package runnerengine

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/platform/fileidentity"
	"agentrepo/internal/runner/livesync"
)

// projectionSourceOK must reject a same-size middle rewrite, a truncate-and-regrow,
// and a missing acknowledged prefix. It must fail closed on a compressed source.
func TestProjectionSourceRejectsRewrittenPrefix(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rollout.jsonl")
	orig := "{\"a\":1}\n{\"b\":2}\n"
	if err := os.WriteFile(path, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	sum, _, err := livesync.PrefixDigest(ctx, path, int64(len(orig)), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	id, err := fileidentity.ID(path)
	if err != nil {
		t.Fatal(err)
	}
	state := livesync.ProjectionState{SourceKey: "s", Generation: 1, Identity: id, PrefixSHA256: sum,
		ProjectionHead: livesync.ProjectionHead{Offset: int64(len(orig))}}

	if ok, err := projectionSourceOK(ctx, path, state); err != nil || !ok {
		t.Fatalf("unchanged source must verify: %v %v", ok, err)
	}
	// Same size, middle byte changed.
	if err := os.WriteFile(path, []byte("{\"a\":1}\n{\"b\":9}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, _ := projectionSourceOK(ctx, path, state); ok {
		t.Fatal("a same-size middle rewrite must fail the prefix check")
	}
	// Truncated, then regrown with different content.
	if err := os.WriteFile(path, []byte("{\"x\":0}\n{\"y\":0}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, _ := projectionSourceOK(ctx, path, state); ok {
		t.Fatal("a regrown file with different acknowledged bytes must not verify")
	}
	// Shorter than the acknowledged cursor.
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, _ := projectionSourceOK(ctx, path, state); ok {
		t.Fatal("a source shorter than the cursor must not verify")
	}
}

func TestProjectionSourceFailsClosedOnCompressedArchive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.jsonl")
	// gzip magic followed by arbitrary bytes.
	if err := os.WriteFile(path, []byte{0x1f, 0x8b, 8, 0, 0, 0, 0, 0}, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := projectionSourceOK(context.Background(), path, livesync.ProjectionState{}); err == nil {
		t.Fatal("a compressed source must fail closed")
	}
}
