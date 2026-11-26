package livesync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

const nativeTestKey = "lineage-native-1"

// nativeTestAdapter decodes user and assistant lines and counts every Decode call.
type nativeTestAdapter struct {
	decodes  *int
	onDecode func()
}

func (a nativeTestAdapter) Name() string                    { return "native-test" }
func (a nativeTestAdapter) RootDir(home string) string      { return home }
func (a nativeTestAdapter) Match(string) bool               { return false }
func (a nativeTestAdapter) Titles(string) map[string]string { return nil }
func (a nativeTestAdapter) Inspect(string, int64) (sessions.TranscriptInfo, []sessions.Warning, error) {
	return sessions.TranscriptInfo{}, nil, nil
}
func (a nativeTestAdapter) ResumeArgs(string) []string { return nil }
func (a nativeTestAdapter) Decode(line []byte) ([]sessions.Message, []sessions.Warning) {
	*a.decodes++
	if a.onDecode != nil {
		a.onDecode()
	}
	var r struct {
		Type    string `json:"type"`
		Message struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &r) != nil || (r.Type != "user" && r.Type != "assistant") {
		return nil, nil
	}
	return []sessions.Message{{Role: r.Message.Role, Text: r.Message.Content}}, nil
}

// nativeTestRecords returns n native lines: user and assistant turns (one with a token to redact),
// and status records that produce no message.
func nativeTestRecords(n int) []string {
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		var line string
		switch i % 3 {
		case 0:
			line = fmt.Sprintf(`{"type":"user","message":{"role":"user","content":"u-%d 闂"}}`, i)
		case 1:
			line = fmt.Sprintf(`{"type":"assistant","message":{"role":"assistant","content":"a-%d token=sk-ant-%020d"}}`, i, i)
		default:
			line = fmt.Sprintf(`{"payload":{"n":%d,"pad":"%s"}}`, i, strings.Repeat("p", i%5*30))
		}
		out = append(out, line+"\n")
	}
	return out
}

func newNativeTestStore(t *testing.T) NativeWindowStore {
	t.Helper()
	return NativeWindowStore{Dir: filepath.Join(t.TempDir(), "index"), FormatID: "test-native-v1"}
}

func writeNativeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func fullNativeRead(t *testing.T, src string) lineage.Transcript {
	t.Helper()
	var n int
	full, err := lineage.ReadTranscript(context.Background(), strings.NewReader(src), nativeTestAdapter{decodes: &n})
	if err != nil {
		t.Fatal(err)
	}
	return full
}

// chainNativeRead reads consecutive windows from hub until More is false.
func chainNativeRead(t *testing.T, st NativeWindowStore, path string, adapter sessions.TranscriptAdapter, hub lineage.Head) []NativeWindow {
	t.Helper()
	var out []NativeWindow
	for {
		w, err := st.Read(context.Background(), nativeTestKey, path, adapter, hub)
		if err != nil {
			t.Fatalf("window %d: %v", len(out), err)
		}
		out = append(out, w)
		if !w.More {
			return out
		}
		if len(out) > 10000 {
			t.Fatal("chain did not end")
		}
		hub = w.Transcript.Heads[len(w.Transcript.Heads)-1]
	}
}

// checkAnchors verifies every stored anchor against the file: its SHA is the hash of the parsed
// prefix, and its heads are the heads of a full read.
func checkAnchors(t *testing.T, st NativeWindowStore, raw string, full lineage.Transcript) {
	t.Helper()
	idx, err := st.load(nativeTestKey)
	if err != nil {
		t.Fatal(err)
	}
	if len(idx.Anchors) == 0 {
		t.Fatal("no anchors persisted")
	}
	for _, a := range idx.Anchors {
		sum := sha256.Sum256([]byte(raw)[:a.Cut.Offset])
		if hex.EncodeToString(sum[:]) != a.SHA256 {
			t.Fatalf("anchor at %d records: SHA is not the hash of the parsed prefix", a.Head.Records)
		}
		if a.Head != full.Heads[a.Head.Records] || a.Cut.Records != a.Head.Records {
			t.Fatalf("anchor at %d records does not match the full read", a.Head.Records)
		}
	}
}

func readIndexBytes(t *testing.T, st NativeWindowStore) []byte {
	t.Helper()
	raw, err := os.ReadFile(st.indexPath(nativeTestKey))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// A chain of windows reproduces ReadTranscript exactly, and every persisted anchor hashes the
// bytes the parser consumed, not the look-ahead record.
func TestNativeWindowChainMatchesFullRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native.jsonl")
	raw := strings.Join(nativeTestRecords(700), "")
	writeNativeFile(t, path, raw)
	full := fullNativeRead(t, raw)
	st := newNativeTestStore(t)
	var decodes int
	windows := chainNativeRead(t, st, path, nativeTestAdapter{decodes: &decodes}, lineage.EmptyHead())
	if len(windows) != 3 {
		t.Fatalf("got %d windows, want 3 for 700 records", len(windows))
	}
	var lines []string
	var heads []lineage.Head
	for i, w := range windows {
		if len(w.Transcript.Lines) > nativeWindowMaxRecords || w.ObservedSize != int64(len(raw)) || !w.Transcript.Complete {
			t.Fatalf("window %d: lines=%d observed=%d complete=%v", i, len(w.Transcript.Lines), w.ObservedSize, w.Transcript.Complete)
		}
		if w.More != (i < len(windows)-1) || w.Transcript.Base != w.Transcript.Heads[0] {
			t.Fatalf("window %d: more=%v base/heads mismatch", i, w.More)
		}
		lines = append(lines, w.Transcript.Lines...)
		heads = append(heads, w.Transcript.Heads[1:]...)
	}
	if !reflect.DeepEqual(lines, full.Lines) || !reflect.DeepEqual(heads, full.Heads[1:]) {
		t.Fatal("chained windows differ from ReadTranscript")
	}
	if last := windows[len(windows)-1].Transcript; last.Cut != full.Cut {
		t.Fatalf("final cut %+v, want %+v", last.Cut, full.Cut)
	}
	checkAnchors(t, st, raw, full)
}

// With no anchor, the first window of an empty hub parses only one window: 256 records plus one look-ahead.
func TestNativeWindowEmptyHubParsesOnlyFirstWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native.jsonl")
	writeNativeFile(t, path, strings.Join(nativeTestRecords(700), ""))
	var decodes int
	w, err := newNativeTestStore(t).Read(context.Background(), nativeTestKey, path, nativeTestAdapter{decodes: &decodes}, lineage.EmptyHead())
	if err != nil {
		t.Fatal(err)
	}
	if len(w.Transcript.Lines) != nativeWindowMaxRecords || !w.More || decodes != nativeWindowMaxRecords+1 {
		t.Fatalf("lines=%d more=%v decodes=%d", len(w.Transcript.Lines), w.More, decodes)
	}
}

// A restarted worker with a new store resumes from the stored anchor. It re-hashes the prefix but
// parses only the new records.
func TestNativeWindowRestartParsesOnlyNewRecords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native.jsonl")
	all := nativeTestRecords(705)
	raw := strings.Join(all[:700], "")
	writeNativeFile(t, path, raw)
	st := newNativeTestStore(t)
	var first int
	chainNativeRead(t, st, path, nativeTestAdapter{decodes: &first}, lineage.EmptyHead())
	full := fullNativeRead(t, raw)

	raw2 := strings.Join(all, "")
	writeNativeFile(t, path, raw2)
	restarted := NativeWindowStore{Dir: st.Dir, FormatID: st.FormatID}
	var decodes int
	w, err := restarted.Read(context.Background(), nativeTestKey, path, nativeTestAdapter{decodes: &decodes}, full.Heads[700])
	if err != nil {
		t.Fatal(err)
	}
	full2 := fullNativeRead(t, raw2)
	if !reflect.DeepEqual(w.Transcript.Lines, full2.Lines[700:]) || w.More || !w.Transcript.Complete {
		t.Fatalf("restart window: lines=%d more=%v", len(w.Transcript.Lines), w.More)
	}
	if decodes != 5 {
		t.Fatalf("restart parsed %d records, want only the 5 new ones", decodes)
	}
}

// A hub behind the cached tail uses the closest stored anchor at or below it, or the empty anchor.
func TestNativeWindowHubBehindCachedTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native.jsonl")
	raw := strings.Join(nativeTestRecords(700), "")
	writeNativeFile(t, path, raw)
	st := newNativeTestStore(t)
	var decodes int
	adapter := nativeTestAdapter{decodes: &decodes}
	chainNativeRead(t, st, path, adapter, lineage.EmptyHead())
	full := fullNativeRead(t, raw)
	w, err := st.Read(context.Background(), nativeTestKey, path, adapter, full.Heads[100])
	if err != nil {
		t.Fatal(err)
	}
	if w.Transcript.Base != full.Heads[100] || !reflect.DeepEqual(w.Transcript.Lines, full.Lines[100:100+nativeWindowMaxRecords]) {
		t.Fatal("window behind cached tail differs from the full read")
	}
}

// A metadata-only rewrite changes the native bytes before stored anchors. The canonical history
// does not change, so the store rebuilds from empty, and the window still matches the Hub head.
func TestNativeWindowNativeOnlyRewriteRebuilds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native.jsonl")
	raw := strings.Join(nativeTestRecords(700), "")
	writeNativeFile(t, path, raw)
	st := newNativeTestStore(t)
	var first int
	chainNativeRead(t, st, path, nativeTestAdapter{decodes: &first}, lineage.EmptyHead())
	full := fullNativeRead(t, raw)

	rewritten := strings.ReplaceAll(raw, `"type":"user"`, `"type": "user"`)
	writeNativeFile(t, path, rewritten)
	fullRewritten := fullNativeRead(t, rewritten)
	if !reflect.DeepEqual(fullRewritten.Heads, full.Heads) || fullRewritten.Cut == full.Cut {
		t.Fatal("fixture: rewrite must keep canonical heads and change native cuts")
	}
	restarted := NativeWindowStore{Dir: st.Dir, FormatID: st.FormatID}
	var decodes int
	adapter := nativeTestAdapter{decodes: &decodes}
	w, err := restarted.Read(context.Background(), nativeTestKey, path, adapter, full.Heads[300])
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(w.Transcript.Lines, full.Lines[300:300+nativeWindowMaxRecords]) || decodes <= 300 {
		t.Fatalf("rebuild window wrong: lines=%d decodes=%d", len(w.Transcript.Lines), decodes)
	}
	chainNativeRead(t, restarted, path, adapter, w.Transcript.Heads[len(w.Transcript.Heads)-1])
	checkAnchors(t, restarted, rewritten, fullRewritten)
}

// A same-size canonical change with restored mtime is caught by the Hub head, not by size or mtime.
func TestNativeWindowSameSizeCanonicalChangeConflicts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native.jsonl")
	raw := strings.Join(nativeTestRecords(700), "")
	writeNativeFile(t, path, raw)
	st := newNativeTestStore(t)
	var decodes int
	adapter := nativeTestAdapter{decodes: &decodes}
	chainNativeRead(t, st, path, adapter, lineage.EmptyHead())
	full := fullNativeRead(t, raw)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	changed := strings.Replace(raw, "u-51 ", "u-52 ", 1)
	if len(changed) != len(raw) || changed == raw {
		t.Fatal("fixture: change must keep the size")
	}
	writeNativeFile(t, path, changed)
	if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	w, err := st.Read(context.Background(), nativeTestKey, path, adapter, full.Heads[300])
	if !errors.Is(err, ErrNativeCanonicalConflict) || !errors.Is(err, lineage.ErrConflict) || !reflect.DeepEqual(w, NativeWindow{}) {
		t.Fatalf("got window=%+v err=%v, want canonical conflict", w, err)
	}
}

// A file shorter than the Hub is a conflict. The index is not replaced.
func TestNativeWindowTruncatedBelowHubConflicts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native.jsonl")
	raw := strings.Join(nativeTestRecords(700), "")
	writeNativeFile(t, path, raw)
	st := newNativeTestStore(t)
	var decodes int
	adapter := nativeTestAdapter{decodes: &decodes}
	chainNativeRead(t, st, path, adapter, lineage.EmptyHead())
	full := fullNativeRead(t, raw)
	indexBefore := readIndexBytes(t, st)
	writeNativeFile(t, path, strings.Join(nativeTestRecords(100), ""))
	w, err := st.Read(context.Background(), nativeTestKey, path, adapter, full.Heads[300])
	if !errors.Is(err, ErrNativeCanonicalConflict) || !reflect.DeepEqual(w, NativeWindow{}) {
		t.Fatalf("got window=%+v err=%v, want canonical conflict", w, err)
	}
	if !bytes.Equal(indexBefore, readIndexBytes(t, st)) {
		t.Fatal("failed read replaced the index")
	}
}

// A canceled read returns the zero window, and the stored index is unchanged, both before the
// read starts and in the middle of it.
func TestNativeWindowCancelKeepsIndex(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native.jsonl")
	writeNativeFile(t, path, strings.Join(nativeTestRecords(700), ""))
	st := newNativeTestStore(t)
	var decodes int
	chainNativeRead(t, st, path, nativeTestAdapter{decodes: &decodes}, lineage.EmptyHead())
	indexBefore := readIndexBytes(t, st)

	done, cancel := context.WithCancel(context.Background())
	cancel()
	w, err := st.Read(done, nativeTestKey, path, nativeTestAdapter{decodes: &decodes}, lineage.EmptyHead())
	if !errors.Is(err, context.Canceled) || !reflect.DeepEqual(w, NativeWindow{}) {
		t.Fatalf("pre-canceled: window=%+v err=%v", w, err)
	}

	ctx, cancelMid := context.WithCancel(context.Background())
	defer cancelMid()
	var seen int
	adapter := nativeTestAdapter{decodes: &seen, onDecode: func() {
		if seen == 10 {
			cancelMid()
		}
	}}
	w, err = st.Read(ctx, nativeTestKey, path, adapter, lineage.EmptyHead())
	if !errors.Is(err, context.Canceled) || !reflect.DeepEqual(w, NativeWindow{}) {
		t.Fatalf("mid-read: window=%+v err=%v", w, err)
	}
	if !bytes.Equal(indexBefore, readIndexBytes(t, st)) {
		t.Fatal("canceled read replaced the index")
	}
}

// Malformed, mismatched and unknown-version index files fail closed and are never overwritten.
func TestNativeWindowCorruptIndexFailsClosed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native.jsonl")
	writeNativeFile(t, path, strings.Join(nativeTestRecords(300), ""))
	st := newNativeTestStore(t)
	var decodes int
	chainNativeRead(t, st, path, nativeTestAdapter{decodes: &decodes}, lineage.EmptyHead())
	orig := readIndexBytes(t, st)
	edit := func(f func(doc map[string]any)) []byte {
		var doc map[string]any
		if err := json.Unmarshal(orig, &doc); err != nil {
			t.Fatal(err)
		}
		f(doc)
		out, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	anchor := func(doc map[string]any, i int) map[string]any {
		return doc["anchors"].([]any)[i].(map[string]any)
	}
	cases := map[string]struct {
		raw  []byte
		want error
	}{
		"garbage":           {[]byte("not json"), ErrNativeIndexCorrupt},
		"trailing data":     {append(append([]byte{}, orig...), "{}"...), ErrNativeIndexCorrupt},
		"version two":       {edit(func(d map[string]any) { d["version"] = 2 }), ErrNativeIndexVersion},
		"unknown field":     {edit(func(d map[string]any) { d["extra"] = 1 }), ErrNativeIndexCorrupt},
		"owner mismatch":    {edit(func(d map[string]any) { d["format"] = "other" }), ErrNativeIndexCorrupt},
		"bad sha":           {edit(func(d map[string]any) { anchor(d, 0)["sha256"] = "ZZ" }), ErrNativeIndexCorrupt},
		"hasher of another": {edit(func(d map[string]any) { anchor(d, 0)["hasher"] = anchor(d, 1)["hasher"] }), ErrNativeIndexCorrupt},
		"cut count differs": {edit(func(d map[string]any) { anchor(d, 0)["cut"].(map[string]any)["recordCount"] = 999 }), ErrNativeIndexCorrupt},
		"adapter version":   {edit(func(d map[string]any) { anchor(d, 0)["cut"].(map[string]any)["adapterVersion"] = "x" }), ErrNativeIndexCorrupt},
		"unsorted anchors": {edit(func(d map[string]any) {
			a := d["anchors"].([]any)
			a[0], a[1] = a[1], a[0]
		}), ErrNativeIndexCorrupt},
	}
	for name, c := range cases {
		if err := os.WriteFile(st.indexPath(nativeTestKey), c.raw, 0o600); err != nil {
			t.Fatal(err)
		}
		w, err := st.Read(context.Background(), nativeTestKey, path, nativeTestAdapter{decodes: &decodes}, lineage.EmptyHead())
		if !errors.Is(err, c.want) || !reflect.DeepEqual(w, NativeWindow{}) {
			t.Errorf("%s: window=%+v err=%v, want %v", name, w, err, c.want)
		}
		if !bytes.Equal(c.raw, readIndexBytes(t, st)) {
			t.Errorf("%s: index was overwritten", name)
		}
	}
}

// Size and record limits are enforced by the store and the record reader.
func TestNativeWindowSourceAndRecordLimits(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native.jsonl")
	writeNativeFile(t, path, strings.Join(nativeTestRecords(10), ""))
	var decodes int
	adapter := nativeTestAdapter{decodes: &decodes}
	small := newNativeTestStore(t)
	small.MaxSourceBytes = 10
	if _, err := small.Read(context.Background(), nativeTestKey, path, adapter, lineage.EmptyHead()); !errors.Is(err, ErrNativeSourceTooLarge) {
		t.Fatalf("oversize source: %v", err)
	}
	huge := newNativeTestStore(t)
	huge.MaxSourceBytes = 8<<30 + 1
	if _, err := huge.Read(context.Background(), nativeTestKey, path, adapter, lineage.EmptyHead()); !errors.Is(err, ErrNativeConfig) {
		t.Fatalf("limit above 8 GiB: %v", err)
	}
	st := newNativeTestStore(t)
	for name, line := range map[string]string{
		"raw record above 4 MiB":         `{"type":"user","message":{"role":"user","content":"` + strings.Repeat("x", 5<<20) + `"}}` + "\n",
		"canonical record above 512 KiB": `{"type":"user","message":{"role":"user","content":"` + strings.Repeat("y", 600<<10) + `"}}` + "\n",
	} {
		writeNativeFile(t, path, line)
		w, err := st.Read(context.Background(), nativeTestKey, path, adapter, lineage.EmptyHead())
		if err == nil || !reflect.DeepEqual(w, NativeWindow{}) {
			t.Errorf("%s: window=%+v err=%v, want error", name, w, err)
		}
	}
}

// Each window feeds the parser at most the raw section limit. Lowering the limit makes the chain
// longer, and the chained result still matches the full read.
func TestNativeWindowRawSectionBound(t *testing.T) {
	old := nativeWindowRawLimit
	nativeWindowRawLimit = 4096
	t.Cleanup(func() { nativeWindowRawLimit = old })
	path := filepath.Join(t.TempDir(), "native.jsonl")
	raw := strings.Join(nativeTestRecords(700), "")
	writeNativeFile(t, path, raw)
	full := fullNativeRead(t, raw)
	st := newNativeTestStore(t)
	var decodes int
	windows := chainNativeRead(t, st, path, nativeTestAdapter{decodes: &decodes}, lineage.EmptyHead())
	if len(windows) < 10 {
		t.Fatalf("only %d windows with a 4 KiB section", len(windows))
	}
	var lines []string
	var prev int64
	for i, w := range windows {
		if w.Transcript.Cut.Offset-prev > nativeWindowRawLimit || !w.Transcript.Complete {
			t.Fatalf("window %d: consumed %d bytes, complete=%v", i, w.Transcript.Cut.Offset-prev, w.Transcript.Complete)
		}
		prev = w.Transcript.Cut.Offset
		lines = append(lines, w.Transcript.Lines...)
	}
	if !reflect.DeepEqual(lines, full.Lines) {
		t.Fatal("chained windows differ from ReadTranscript")
	}
}

// An unterminated last line is not an incomplete source once the window stops at a limit, and at
// the end of the source it leaves More and Complete false.
func TestNativeWindowPartialTailFlags(t *testing.T) {
	recs := nativeTestRecords(10)
	partial := `{"type":"user","message":{"role":"user","content":"tail`
	path := filepath.Join(t.TempDir(), "native.jsonl")
	writeNativeFile(t, path, strings.Join(recs, "")+partial)
	st := newNativeTestStore(t)
	var decodes int
	adapter := nativeTestAdapter{decodes: &decodes}
	w, err := st.Read(context.Background(), nativeTestKey, path, adapter, lineage.EmptyHead())
	if err != nil {
		t.Fatal(err)
	}
	full := fullNativeRead(t, strings.Join(recs, ""))
	if w.More || w.Transcript.Complete || !reflect.DeepEqual(w.Transcript.Lines, full.Lines) || w.Transcript.Cut != full.Cut {
		t.Fatalf("partial tail: more=%v complete=%v lines=%d", w.More, w.Transcript.Complete, len(w.Transcript.Lines))
	}
	writeNativeFile(t, path, strings.Join(recs, "")+partial+` done"}}`+"\n")
	w, err = st.Read(context.Background(), nativeTestKey, path, adapter, full.Heads[10])
	if err != nil {
		t.Fatal(err)
	}
	if w.More || !w.Transcript.Complete || len(w.Transcript.Lines) != 1 {
		t.Fatalf("completed tail: more=%v complete=%v lines=%d", w.More, w.Transcript.Complete, len(w.Transcript.Lines))
	}
}

// A 520 MiB sparse source is never read whole for an empty hub. The first window stops at its
// record limit, and ObservedSize reports the full size.
func TestNativeWindowSparseLargeSource(t *testing.T) {
	if testing.Short() {
		t.Skip("creates a 520 MiB sparse file")
	}
	path := filepath.Join(t.TempDir(), "sparse.jsonl")
	writeNativeFile(t, path, strings.Join(nativeTestRecords(300), ""))
	const size = 520 << 20
	if err := os.Truncate(path, size); err != nil {
		t.Fatal(err)
	}
	var decodes int
	start := time.Now()
	w, err := newNativeTestStore(t).Read(context.Background(), nativeTestKey, path, nativeTestAdapter{decodes: &decodes}, lineage.EmptyHead())
	if err != nil {
		t.Fatal(err)
	}
	if w.ObservedSize != size || len(w.Transcript.Lines) != nativeWindowMaxRecords || !w.More || time.Since(start) > 20*time.Second {
		t.Fatalf("observed=%d lines=%d more=%v", w.ObservedSize, len(w.Transcript.Lines), w.More)
	}
}

// ReadPermit brackets every native read, and a denial aborts Read with the zero window and no save.
func TestNativeWindowReadPermitBracketsReads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native.jsonl")
	raw := strings.Join(nativeTestRecords(700), "")
	writeNativeFile(t, path, raw)
	full := fullNativeRead(t, raw)
	st := newNativeTestStore(t)
	var calls, releases int
	st.ReadPermit = func(context.Context, int64) (func(), error) {
		calls++
		return func() { releases++ }, nil
	}
	var decodes int
	adapter := nativeTestAdapter{decodes: &decodes}
	chainNativeRead(t, st, path, adapter, lineage.EmptyHead())
	if calls == 0 || calls != releases {
		t.Fatalf("permit calls=%d releases=%d", calls, releases)
	}
	denied := errors.New("permit denied")
	st.ReadPermit = func(context.Context, int64) (func(), error) { return nil, denied }
	indexBefore := readIndexBytes(t, st)
	w, err := st.Read(context.Background(), nativeTestKey, path, adapter, full.Heads[300])
	if !errors.Is(err, denied) || !reflect.DeepEqual(w, NativeWindow{}) {
		t.Fatalf("denied: window=%+v err=%v", w, err)
	}
	if !bytes.Equal(indexBefore, readIndexBytes(t, st)) {
		t.Fatal("denied read replaced the index")
	}
}

// appendNativeFile appends content to an existing native file.
func appendNativeFile(t *testing.T, path, content string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// mutateOnFirstRead runs mutate once, before the first native read after the file was opened.
// ReadPermit runs before every ReadAt, so the mutation lands at a fixed point in the read.
func mutateOnFirstRead(st *NativeWindowStore, mutate func()) {
	done := false
	st.ReadPermit = func(context.Context, int64) (func(), error) {
		if !done {
			done = true
			mutate()
		}
		return nil, nil
	}
}

// Growth during a read is a race even though the window never reads past the observed size. The
// read returns the zero window and leaves the index unchanged.
func TestNativeWindowGrowthDuringReadIsRace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native.jsonl")
	writeNativeFile(t, path, strings.Join(nativeTestRecords(300), ""))
	st := newNativeTestStore(t)
	var decodes int
	adapter := nativeTestAdapter{decodes: &decodes}
	chainNativeRead(t, st, path, adapter, lineage.EmptyHead())
	indexBefore := readIndexBytes(t, st)
	mutateOnFirstRead(&st, func() { appendNativeFile(t, path, nativeTestRecords(301)[300]) })
	w, err := st.Read(context.Background(), nativeTestKey, path, adapter, lineage.EmptyHead())
	if !errors.Is(err, ErrNativeRace) || !reflect.DeepEqual(w, NativeWindow{}) {
		t.Fatalf("growth: window=%+v err=%v, want ErrNativeRace", w, err)
	}
	if !bytes.Equal(indexBefore, readIndexBytes(t, st)) {
		t.Fatal("growth race replaced the index")
	}
}

// A same-size rewrite that moves mtime during a read is a race. The zero window is returned and
// the index is unchanged. Only the metadata change is visible here, so this test does not claim to
// detect a rewrite that restores mtime.
func TestNativeWindowSameSizeMtimeChangeDuringReadIsRace(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native.jsonl")
	raw := strings.Join(nativeTestRecords(300), "")
	writeNativeFile(t, path, raw)
	st := newNativeTestStore(t)
	var decodes int
	adapter := nativeTestAdapter{decodes: &decodes}
	chainNativeRead(t, st, path, adapter, lineage.EmptyHead())
	indexBefore := readIndexBytes(t, st)
	rewritten := strings.Replace(raw, "a-151 ", "a-152 ", 1)
	if len(rewritten) != len(raw) || rewritten == raw {
		t.Fatal("fixture: rewrite must keep the size and change one record")
	}
	mutateOnFirstRead(&st, func() {
		writeNativeFile(t, path, rewritten)
		later := time.Now().Add(time.Hour)
		if err := os.Chtimes(path, later, later); err != nil {
			t.Fatal(err)
		}
	})
	w, err := st.Read(context.Background(), nativeTestKey, path, adapter, lineage.EmptyHead())
	if !errors.Is(err, ErrNativeRace) || !reflect.DeepEqual(w, NativeWindow{}) {
		t.Fatalf("same-size mtime change: window=%+v err=%v, want ErrNativeRace", w, err)
	}
	if !bytes.Equal(indexBefore, readIndexBytes(t, st)) {
		t.Fatal("race replaced the index")
	}
}

// Two windows, the second ending in an unterminated line. The first window has More set, but no
// window reports a complete tail, because the file's last byte is not a newline.
func TestNativeWindowUnterminatedTailNeverGloballyComplete(t *testing.T) {
	recs := nativeTestRecords(300)
	partial := `{"type":"user","message":{"role":"user","content":"tail`
	path := filepath.Join(t.TempDir(), "native.jsonl")
	writeNativeFile(t, path, strings.Join(recs, "")+partial)
	st := newNativeTestStore(t)
	var decodes int
	windows := chainNativeRead(t, st, path, nativeTestAdapter{decodes: &decodes}, lineage.EmptyHead())
	if len(windows) != 2 || !windows[0].More {
		t.Fatalf("got %d windows, want 2 with More on the first", len(windows))
	}
	var lines []string
	for i, w := range windows {
		if w.Transcript.Complete {
			t.Fatalf("window %d: Complete true although the file ends in an unterminated line", i)
		}
		lines = append(lines, w.Transcript.Lines...)
	}
	if full := fullNativeRead(t, strings.Join(recs, "")); !reflect.DeepEqual(lines, full.Lines) {
		t.Fatal("complete records differ from ReadTranscript")
	}
}

// The anchor set stays at nativeIndexMaxAnchors, keeps its first and last anchors, and stays chained.
func TestNativeWindowAnchorSetIsBoundedAndChained(t *testing.T) {
	var idx nativeIndex
	mk := func(r int64) storedAnchor {
		return storedAnchor{
			Cut:  lineage.NativeCut{Offset: r * 100, Records: r, Hash: strings.Repeat("a", 64), AdapterVersion: lineage.RecordFormat},
			Head: lineage.Head{Offset: r * 90, Records: r, Hash: strings.Repeat("b", 64)},
		}
	}
	for r := int64(1); r <= nativeIndexMaxAnchors+2; r++ {
		addAnchor(&idx, mk(r))
	}
	if len(idx.Anchors) != nativeIndexMaxAnchors {
		t.Fatalf("anchors=%d, want %d", len(idx.Anchors), nativeIndexMaxAnchors)
	}
	if idx.Anchors[0].Head.Records != 1 || idx.Anchors[len(idx.Anchors)-1].Head.Records != nativeIndexMaxAnchors+2 {
		t.Fatal("first or last anchor was dropped")
	}
	for i := 1; i < len(idx.Anchors); i++ {
		if !chained(idx.Anchors[i-1], idx.Anchors[i]) {
			t.Fatalf("anchors %d and %d are not chained", i-1, i)
		}
	}
	// An anchor whose native offset contradicts the others drops every stored anchor it cannot share a
	// file with, and keeps the rest chained to it.
	stale := mk(5)
	stale.Cut.Offset = 1
	addAnchor(&idx, stale)
	for _, a := range idx.Anchors {
		if a.Head.Records < 5 {
			t.Fatalf("anchor at %d records has a larger native offset than the new anchor and survived", a.Head.Records)
		}
		if a.Head.Records != stale.Head.Records && !chained(a, stale) {
			t.Fatalf("anchor at %d records kept but is not chained to the new anchor", a.Head.Records)
		}
	}
	for i := 1; i < len(idx.Anchors); i++ {
		if !chained(idx.Anchors[i-1], idx.Anchors[i]) {
			t.Fatalf("anchors %d and %d are not chained after the update", i-1, i)
		}
	}
}

// nativeMergeTestAnchor builds an anchor whose native and canonical offsets grow with its record
// count, so two such anchors chain exactly when their record counts are compatible.
func nativeMergeTestAnchor(records int64) storedAnchor {
	return storedAnchor{
		Cut:    lineage.NativeCut{Offset: records * 100, Records: records, Hash: strings.Repeat("a", 64), AdapterVersion: lineage.RecordFormat},
		Head:   lineage.Head{Offset: records * 90, Records: records, Hash: strings.Repeat("b", 64)},
		SHA256: strings.Repeat("c", 64),
	}
}

func nativeMergeTestRecords(idx nativeIndex) []int64 {
	out := make([]int64, len(idx.Anchors))
	for i, a := range idx.Anchors {
		out[i] = a.Head.Records
	}
	return out
}

// Two concurrent readers of one native file persist different anchor sets. The save reloads the
// freshest index and unions chained anchors, so no reader overwrites the other's verified anchors.
// A base anchor that does not chain with the computed set belongs to another generation of the
// file and is dropped instead of being mixed in.
func TestNativeWindowMergeAnchorsUnionsConcurrentIndexes(t *testing.T) {
	meta := func(anchors ...storedAnchor) nativeIndex {
		return nativeIndex{Version: nativeIndexVersion, Format: "test-native-v1", KeyDigest: "digest", Anchors: anchors}
	}
	base := meta(nativeMergeTestAnchor(10), nativeMergeTestAnchor(30))
	computed := meta(nativeMergeTestAnchor(10), nativeMergeTestAnchor(20), nativeMergeTestAnchor(40))
	if got, want := nativeMergeTestRecords(mergeAnchors(base, computed, nil)), []int64{10, 20, 30, 40}; !reflect.DeepEqual(got, want) {
		t.Fatalf("merged anchors = %v, want %v", got, want)
	}

	// An anchor that this read proved stale is never re-added from the reloaded index, even when
	// its offsets still chain with the fresh anchors.
	if got, want := nativeMergeTestRecords(mergeAnchors(base, computed, base.Anchors[1:])), []int64{10, 20, 40}; !reflect.DeepEqual(got, want) {
		t.Fatalf("merged stale anchors = %v, want %v", got, want)
	}

	// The same record count with a different native cut means the file was rewritten between the
	// two reads: computed was just verified against the current bytes, so it wins and base's
	// conflicting anchor is dropped rather than producing two anchors at one record count.
	conflict := meta(nativeMergeTestAnchor(10), storedAnchor{
		Cut:    lineage.NativeCut{Offset: 9000, Records: 30, Hash: strings.Repeat("a", 64), AdapterVersion: lineage.RecordFormat},
		Head:   lineage.Head{Offset: 9000, Records: 30, Hash: strings.Repeat("b", 64)},
		SHA256: strings.Repeat("c", 64),
	})
	if got, want := nativeMergeTestRecords(mergeAnchors(conflict, computed, nil)), []int64{10, 20, 40}; !reflect.DeepEqual(got, want) {
		t.Fatalf("merged conflicting anchors = %v, want %v", got, want)
	}
	// The index must stay ordered and chained whatever the merge kept.
	merged := mergeAnchors(conflict, computed, nil)
	for i := 1; i < len(merged.Anchors); i++ {
		if !chained(merged.Anchors[i-1], merged.Anchors[i]) {
			t.Fatalf("anchors %d and %d are not chained after the merge", merged.Anchors[i-1].Head.Records, merged.Anchors[i].Head.Records)
		}
	}
}

// Concurrent Read calls for one (Dir, FormatID, key) must not lose anchors and must observe native
// records appended between reads. Eight readers with different hubs run while a writer appends 120
// records over 40 rounds. The gate keeps an append out of an open Read window, so a successful Read
// never reports a metadata race; the target is the shared anchor index, which the readers write
// concurrently and which must merge instead of overwrite. Without -race this still repeats the
// contention dozens of times and checks the persisted index for a rollback after every append.
func TestNativeWindowConcurrentReadsKeepAnchors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "native.jsonl")
	all := nativeTestRecords(420)
	initialRaw := strings.Join(all[:300], "")
	finalRaw := strings.Join(all, "")
	writeNativeFile(t, path, initialRaw)
	initialFull := fullNativeRead(t, initialRaw)
	finalFull := fullNativeRead(t, finalRaw)
	st := newNativeTestStore(t)

	hubs := []lineage.Head{initialFull.Heads[100], initialFull.Heads[200], initialFull.Heads[300]}
	const (
		readerCount  = 8
		appendRounds = 40
		perRound     = 3
	)
	var gate sync.RWMutex
	done := make(chan struct{})
	errs := make(chan error, readerCount)
	var reads [readerCount]atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < readerCount; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var decodes int
			adapter := nativeTestAdapter{decodes: &decodes}
			hub := hubs[i%len(hubs)]
			var lastSize int64
			for {
				select {
				case <-done:
					return
				default:
				}
				gate.RLock()
				win, err := st.Read(context.Background(), nativeTestKey, path, adapter, hub)
				gate.RUnlock()
				if err != nil {
					select {
					case errs <- fmt.Errorf("reader %d: %w", i, err):
					default:
					}
					return
				}
				if win.Transcript.Base != hub || !win.Transcript.Complete || len(win.Transcript.Heads) != len(win.Transcript.Lines)+1 {
					select {
					case errs <- fmt.Errorf("reader %d: base=%+v complete=%v heads=%d lines=%d", i, win.Transcript.Base, win.Transcript.Complete, len(win.Transcript.Heads), len(win.Transcript.Lines)):
					default:
					}
					return
				}
				want := finalFull.Lines[hub.Records:]
				mismatch := len(win.Transcript.Lines) > len(want)
				for j := 0; !mismatch && j < len(win.Transcript.Lines); j++ {
					mismatch = win.Transcript.Lines[j] != want[j]
				}
				if mismatch {
					first := 0
					for first < len(win.Transcript.Lines) && first < len(want) && win.Transcript.Lines[first] == want[first] {
						first++
					}
					got, expected := "<none>", "<none>"
					if first < len(win.Transcript.Lines) {
						got = win.Transcript.Lines[first]
					}
					if first < len(want) {
						expected = want[first]
					}
					select {
					case errs <- fmt.Errorf("reader %d: window after %d records does not match (lines=%d wanted=%d first mismatch=%d got=%q want=%q)", i, hub.Records, len(win.Transcript.Lines), len(want), first, got, expected):
					default:
					}
					return
				}
				if win.ObservedSize < lastSize {
					select {
					case errs <- fmt.Errorf("reader %d: observed size went back from %d to %d", i, lastSize, win.ObservedSize):
					default:
					}
					return
				}
				lastSize = win.ObservedSize
				reads[i].Add(1)
			}
		}(i)
	}
	// Let the readers start before the writer takes the gate.
	time.Sleep(10 * time.Millisecond)

	var maxAnchor int64
	for round := 0; round < appendRounds; round++ {
		gate.Lock()
		appendNativeFile(t, path, strings.Join(all[300+round*perRound:300+(round+1)*perRound], ""))
		idx, err := st.load(nativeTestKey)
		gate.Unlock()
		if err != nil {
			t.Fatalf("round %d: load index: %v", round, err)
		}
		if n := len(idx.Anchors); n > 0 {
			newest := idx.Anchors[n-1].Head.Records
			if newest < maxAnchor {
				t.Fatalf("round %d: stored anchors rolled back from record %d to %d", round, maxAnchor, newest)
			}
			maxAnchor = newest
		}
		time.Sleep(2 * time.Millisecond)
	}
	close(done)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	for i := range reads {
		if reads[i].Load() == 0 {
			t.Errorf("reader %d never completed a Read", i)
		}
	}

	// A Read after all appends must observe every appended record, although earlier windows and
	// anchors were produced while the file was shorter.
	var decodes int
	w, err := st.Read(context.Background(), nativeTestKey, path, nativeTestAdapter{decodes: &decodes}, initialFull.Heads[300])
	if err != nil {
		t.Fatal(err)
	}
	want := finalFull.Lines[300:]
	if !reflect.DeepEqual(w.Transcript.Lines, want) || w.More || !w.Transcript.Complete {
		t.Fatalf("final window: lines=%d more=%v complete=%v, want %d appended lines", len(w.Transcript.Lines), w.More, w.Transcript.Complete, len(want))
	}
	if w.ObservedSize != int64(len(finalRaw)) {
		t.Fatalf("final observed size %d, want %d", w.ObservedSize, len(finalRaw))
	}
	checkAnchors(t, st, finalRaw, finalFull)
	idx, err := st.load(nativeTestKey)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(idx.Anchors); n == 0 || idx.Anchors[n-1].Head.Records != int64(len(all)) {
		t.Fatalf("final index does not end at the appended tail: %v", nativeMergeTestRecords(idx))
	}
}
