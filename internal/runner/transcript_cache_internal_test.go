package runner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

type observedAdapter struct {
	sessions.TranscriptAdapter
	after func()
}

func (a observedAdapter) Decode(raw []byte) ([]sessions.Message, []sessions.Warning) {
	var record struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(raw, &record)
	if a.after != nil {
		a.after()
	}
	return []sessions.Message{{Text: record.Text}}, nil
}

func observedFixture(t *testing.T, raw string) (*ProtocolRunner, sessions.Session) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "native.jsonl")
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	// Anchors live under Dir, so every test gets its own temporary directory.
	return &ProtocolRunner{Dir: t.TempDir(), Adapters: map[string]sessions.TranscriptAdapter{"test": observedAdapter{}}}, sessions.Session{Agent: "test", File: path}
}

func TestObservedCacheRejectsSameSizeRewriteWithRestoredTimestamp(t *testing.T) {
	p, item := observedFixture(t, "{\"text\":\"before\"}\n")
	first, err := p.readObserved(context.Background(), item, "copy")
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(item.File)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(item.File, []byte("{\"text\":\"after!\"}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(item.File, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	second, err := p.readObserved(context.Background(), item, "copy")
	if err != nil {
		t.Fatal(err)
	}
	if second.Cut == first.Cut || reflect.DeepEqual(first.Lines, second.Lines) {
		t.Fatal("metadata-only cache returned rewritten prefix")
	}
}

func TestObservedAppendAndIncompleteTailPreserveWholeRecords(t *testing.T) {
	p, item := observedFixture(t, "{\"text\":\"one\"}\n{\"text\":")
	first, err := p.readObserved(context.Background(), item, "copy")
	if err != nil {
		t.Fatal(err)
	}
	if first.Complete || len(first.Lines) != 1 {
		t.Fatalf("partial boundary lost: %+v", first)
	}
	fh, err := os.OpenFile(item.File, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fh.WriteString("\"two\"}\n")
	_ = fh.Close()
	if err != nil {
		t.Fatal(err)
	}
	second, err := p.readObserved(context.Background(), item, "copy")
	if err != nil {
		t.Fatal(err)
	}
	if !second.Complete || len(second.Lines) != 2 || second.Heads[1] != first.Heads[1] {
		t.Fatalf("append lost exact prefix: %+v", second)
	}
}

func TestObservedIncrementalParseErrorNeverUpdatesCache(t *testing.T) {
	p, item := observedFixture(t, "{\"text\":\"one\"}\n")
	if _, err := p.readObserved(context.Background(), item, "copy"); err != nil {
		t.Fatal(err)
	}
	before := p.transcriptCache["copy"]
	fh, err := os.OpenFile(item.File, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = fh.WriteString("not json\n")
	_ = fh.Close()
	if err != nil {
		t.Fatal(err)
	}
	got, err := p.readObserved(context.Background(), item, "copy")
	if err == nil || !reflect.DeepEqual(got, lineage.Transcript{}) {
		t.Fatalf("invalid incremental parse was accepted: %+v %v", got, err)
	}
	if !reflect.DeepEqual(p.transcriptCache["copy"], before) {
		t.Fatal("invalid parse replaced cache")
	}
}

func TestObservedCancelledReadNeverUpdatesCache(t *testing.T) {
	p, item := observedFixture(t, "{\"text\":\"one\"}\n")
	if _, err := p.readObserved(context.Background(), item, "copy"); err != nil {
		t.Fatal(err)
	}
	before := p.transcriptCache["copy"]
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err := p.readObserved(ctx, item, "copy")
	if !errors.Is(err, context.Canceled) || !reflect.DeepEqual(got, lineage.Transcript{}) {
		t.Fatalf("cancelled read accepted: %+v %v", got, err)
	}
	if !reflect.DeepEqual(p.transcriptCache["copy"], before) {
		t.Fatal("cancelled read changed cache")
	}
}

func TestObservedChangedDuringParseRefusesMixedSnapshot(t *testing.T) {
	p, item := observedFixture(t, "{\"text\":\"one\"}\n")
	p.Adapters["test"] = observedAdapter{after: func() {
		fh, err := os.OpenFile(item.File, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		_, err = fh.WriteString("{\"text\":\"two\"}\n")
		_ = fh.Close()
		if err != nil {
			t.Fatal(err)
		}
	}}
	_, err := p.readObserved(context.Background(), item, "copy")
	if !errors.Is(err, errObservedSourceChanged) {
		t.Fatalf("mixed generation accepted: %v", err)
	}
	if len(p.transcriptCache) != 0 {
		t.Fatal("mixed generation cached")
	}
}
