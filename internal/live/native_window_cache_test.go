package livesync

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"agentrepo/internal/sessions/lineage"
)

// P1-14: NativeWindowStore reuses the shared PrefixDigestCache for its anchor
// verification. The second read at the same Hub head must not rehash the whole
// acknowledged prefix, and an append must invalidate that generation again.
func TestNativeWindowStoreUsesSharedPrefixDigestCache(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native.jsonl")
	writeNativeFile(t, path, joinNativeRecords(nativeTestRecords(600)))
	var decodes int
	adapter := nativeTestAdapter{decodes: &decodes}
	cache := NewPrefixDigestCache()
	var permitBytes atomic.Int64
	st := newNativeTestStore(t)
	st.PrefixDigests = cache
	st.ReadPermit = func(_ context.Context, n int64) (func(), error) {
		permitBytes.Add(n)
		return nil, nil
	}
	ctx := context.Background()
	first, err := st.Read(ctx, nativeTestKey, path, adapter, lineage.EmptyHead())
	if err != nil {
		t.Fatal(err)
	}
	hub := first.Transcript.Heads[len(first.Transcript.Heads)-1]

	// Two identical reads: the first verifies the anchor and fills the cache, the
	// second must serve the same verified prefix from the cache.
	start := permitBytes.Load()
	second, err := st.Read(ctx, nativeTestKey, path, adapter, hub)
	if err != nil {
		t.Fatal(err)
	}
	coldBytes := permitBytes.Load() - start
	start = permitBytes.Load()
	third, err := st.Read(ctx, nativeTestKey, path, adapter, hub)
	if err != nil {
		t.Fatal(err)
	}
	warmBytes := permitBytes.Load() - start
	if warmBytes >= coldBytes {
		t.Fatalf("a cache hit read %d bytes, the cold read %d; the prefix was rehashed", warmBytes, coldBytes)
	}
	if !reflect.DeepEqual(second.Transcript, third.Transcript) {
		t.Fatal("the cached-prefix read returned a different window")
	}

	// An append changes the generation, so the next read rehashes the prefix.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte(nativeTestRecords(3)[0])); err != nil {
		t.Fatal(err)
	}
	f.Close()
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
	start = permitBytes.Load()
	if _, err := st.Read(ctx, nativeTestKey, path, adapter, hub); err != nil {
		t.Fatal(err)
	}
	if appended := permitBytes.Load() - start; appended <= warmBytes {
		t.Fatalf("an appended native file reused the cached prefix: %d bytes, warm read %d", appended, warmBytes)
	}
}

// joinNativeRecords concatenates native lines into one transcript body.
func joinNativeRecords(lines []string) string {
	out := ""
	for _, line := range lines {
		out += line
	}
	return out
}
