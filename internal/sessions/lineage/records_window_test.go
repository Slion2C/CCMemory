package lineage

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// windowAt reads the window that follows anchor from src, reopened at the anchor's
// native offset the way a caller must.
func windowAt(src string, anchor TranscriptAnchor, maxRecords int, maxBytes int64) (Transcript, bool, error) {
	return ReadTranscriptWindow(context.Background(), strings.NewReader(src[anchor.Cut.Offset:]), tailAdapter{}, anchor, maxRecords, maxBytes)
}

// prefixAnchor is the anchor after the first k records of lines, built from a full read
// of that prefix.
func prefixAnchor(t *testing.T, lines []string, k int) TranscriptAnchor {
	t.Helper()
	if k == 0 {
		return EmptyAnchor()
	}
	p := mustFull(t, tailSource(lines[:k], ""))
	return TranscriptAnchor{Cut: p.Cut, Head: p.Heads[k]}
}

// chainWindows reads src as consecutive windows. Each call reseeks at the Cut the
// previous window returned, and the retained records are joined into one Transcript.
func chainWindows(t *testing.T, src string, maxRecords int, maxBytes int64) (Transcript, int) {
	t.Helper()
	anchor := EmptyAnchor()
	all := Transcript{Base: anchor.Head, Heads: []Head{anchor.Head}, Cut: anchor.Cut}
	for calls := 1; ; calls++ {
		w, more, err := windowAt(src, anchor, maxRecords, maxBytes)
		if err != nil {
			t.Fatal(err)
		}
		if w.Base != anchor.Head || w.Heads[0] != anchor.Head || len(w.Heads) != len(w.Lines)+1 {
			t.Fatalf("window shape: base=%+v heads0=%+v lines=%d heads=%d", w.Base, w.Heads[0], len(w.Lines), len(w.Heads))
		}
		if more && (len(w.Lines) == 0 || !w.Complete) {
			t.Fatalf("limited window must retain records and report Complete: lines=%d complete=%v", len(w.Lines), w.Complete)
		}
		all.Lines = append(all.Lines, w.Lines...)
		all.Heads = append(all.Heads, w.Heads[1:]...)
		all.Cut, all.Complete = w.Cut, w.Complete
		if !more {
			return all, calls
		}
		anchor = TranscriptAnchor{Cut: w.Cut, Head: w.Heads[len(w.Heads)-1]}
	}
}

func equalLines(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Chained windows of any size must reproduce ReadTranscript's lines, heads and cut.
func TestWindowChainMatchesFull(t *testing.T) {
	lines := tailLines(40)
	for _, partial := range []string{"", `{"type":"user","message":{"role":"user","con`} {
		src := tailSource(lines, partial)
		full := mustFull(t, src)
		for _, limit := range []int{1, 3, 7, 40, 100} {
			got, _ := chainWindows(t, src, limit, 1<<30)
			if !equalLines(got.Lines, full.Lines) || !reflect.DeepEqual(got.Heads, full.Heads) || got.Cut != full.Cut || got.Complete != full.Complete {
				t.Fatalf("partial=%q limit=%d: chained windows differ from ReadTranscript", partial, limit)
			}
		}
	}
}

// A window from any anchor equals the matching tail of the full read, including the
// anchor at the start, at the end, and with an unterminated last line.
func TestWindowFromEveryAnchorMatchesFull(t *testing.T) {
	const n = 30
	lines := tailLines(n)
	for _, partial := range []string{"", `{"type":"user","message":{"role":"user","con`} {
		src := tailSource(lines, partial)
		full := mustFull(t, src)
		for k := 0; k <= n; k++ {
			anchor := prefixAnchor(t, lines, k)
			w, more, err := windowAt(src, anchor, n+1, 1<<30)
			if err != nil || more {
				t.Fatalf("partial=%q anchor=%d: more=%v err=%v", partial, k, more, err)
			}
			if w.Base != anchor.Head || !equalLines(w.Lines, full.Lines[k:]) || !reflect.DeepEqual(w.Heads, full.Heads[k:]) || w.Cut != full.Cut || w.Complete != full.Complete {
				t.Fatalf("partial=%q anchor=%d: window differs from the full tail", partial, k)
			}
		}
	}
}

// Retention stays within the record and byte limits over thousands of records, and
// the slices do not keep capacity from earlier records.
func TestWindowBoundsRetentionAcrossManyRecords(t *testing.T) {
	lines := tailLines(3000)
	src := tailSource(lines, "")
	full := mustFull(t, src)
	const limit = 5
	w, more, err := windowAt(src, EmptyAnchor(), limit, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	if !more || len(w.Lines) != limit || len(w.Heads) != limit+1 || !w.Complete {
		t.Fatalf("limit window: more=%v lines=%d heads=%d complete=%v", more, len(w.Lines), len(w.Heads), w.Complete)
	}
	if w.Cut != prefixAnchor(t, lines, limit).Cut || !equalLines(w.Lines, full.Lines[:limit]) {
		t.Fatalf("retained records or cut do not match the first %d records", limit)
	}
	if cap(w.Lines) > 2*limit || cap(w.Heads) > 2*(limit+1) {
		t.Fatalf("slices hold more capacity than the window: cap lines=%d heads=%d", cap(w.Lines), cap(w.Heads))
	}
	for _, maxBytes := range []int64{1, 100, 300, 5000} {
		var sum int64
		want := 0
		for _, l := range full.Lines {
			if want > 0 && sum+int64(len(l)) > maxBytes {
				break
			}
			sum += int64(len(l))
			want++
		}
		w, more, err := windowAt(src, EmptyAnchor(), 1<<30, maxBytes)
		if err != nil {
			t.Fatal(err)
		}
		if len(w.Lines) != want || more != (want < len(full.Lines)) {
			t.Fatalf("maxBytes=%d: lines=%d more=%v, want %d and more=%v", maxBytes, len(w.Lines), more, want, want < len(full.Lines))
		}
	}
	if got, calls := chainWindows(t, src, limit, 1<<30); calls != 600 || !equalLines(got.Lines, full.Lines) {
		t.Fatalf("chain of %d-record windows: calls=%d, lines differ=%v", limit, calls, !equalLines(got.Lines, full.Lines))
	}
}

func totalAlloc() uint64 {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.TotalAlloc
}

// A small window allocates far less than a full read of the same source, so retention
// is bounded and the full tail is never kept in memory.
func TestWindowAllocatesFarLessThanFullRead(t *testing.T) {
	src := tailSource(tailLines(3000), "")
	before := totalAlloc()
	if _, err := ReadTranscript(context.Background(), strings.NewReader(src), tailAdapter{}); err != nil {
		t.Fatal(err)
	}
	full := totalAlloc() - before
	before = totalAlloc()
	if _, _, err := windowAt(src, EmptyAnchor(), 5, 1<<30); err != nil {
		t.Fatal(err)
	}
	if window := totalAlloc() - before; window*4 > full {
		t.Fatalf("window allocated %d bytes, full read %d", window, full)
	}
}

// Empty sources, unterminated last lines and limits that land exactly on the end.
func TestWindowEmptyTailAndIncompleteLine(t *testing.T) {
	lines := tailLines(10)
	partial := `{"type":"user"`
	full := mustFull(t, tailSource(lines, ""))
	cases := []struct {
		name         string
		src          string
		anchor       TranscriptAnchor
		limit        int
		wantLines    int
		wantMore     bool
		wantComplete bool
		wantCut      NativeCut
	}{
		{"empty source", "", EmptyAnchor(), 10, 0, false, true, EmptyAnchor().Cut},
		{"only a partial line", partial, EmptyAnchor(), 10, 0, false, false, EmptyAnchor().Cut},
		{"anchor at end, nothing follows", tailSource(lines, ""), prefixAnchor(t, lines, 10), 10, 0, false, true, full.Cut},
		{"anchor at end, partial follows", tailSource(lines, partial), prefixAnchor(t, lines, 10), 10, 0, false, false, full.Cut},
		{"limit equals records, clean end", tailSource(lines, ""), EmptyAnchor(), 10, 10, false, true, full.Cut},
		{"limit equals records, partial tail", tailSource(lines, partial), EmptyAnchor(), 10, 10, false, false, full.Cut},
		{"limit below records, partial tail", tailSource(lines, partial), EmptyAnchor(), 4, 4, true, true, prefixAnchor(t, lines, 4).Cut},
	}
	for _, c := range cases {
		w, more, err := windowAt(c.src, c.anchor, c.limit, 1<<30)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if len(w.Lines) != c.wantLines || more != c.wantMore || w.Complete != c.wantComplete || w.Cut != c.wantCut {
			t.Errorf("%s: lines=%d more=%v complete=%v cut=%+v; want lines=%d more=%v complete=%v cut=%+v",
				c.name, len(w.Lines), more, w.Complete, w.Cut, c.wantLines, c.wantMore, c.wantComplete, c.wantCut)
		}
		if w.Heads[0] != c.anchor.Head || len(w.Heads) != len(w.Lines)+1 {
			t.Errorf("%s: heads=%d, want anchor first and one head per line", c.name, len(w.Heads))
		}
	}
}

// One record larger than maxBytes is kept whole, and the window stops after it.
func TestWindowKeepsOversizedFirstRecordWhole(t *testing.T) {
	big := `{"type":"user","message":{"role":"user","content":"` + strings.Repeat("长", 3000) + `"}}` + "\n"
	lines := append([]string{big}, tailLines(6)...)
	src := tailSource(lines, "")
	full := mustFull(t, src)
	const maxBytes = 64
	w, more, err := windowAt(src, EmptyAnchor(), 10, maxBytes)
	if err != nil {
		t.Fatal(err)
	}
	if !more || len(w.Lines) != 1 || w.Lines[0] != full.Lines[0] || len(w.Lines[0]) <= maxBytes {
		t.Fatalf("oversized first record: more=%v lines=%d", more, len(w.Lines))
	}
	if w.Cut != prefixAnchor(t, lines, 1).Cut {
		t.Fatalf("cut must stop after the oversized record")
	}
	if got, _ := chainWindows(t, src, 10, maxBytes); !equalLines(got.Lines, full.Lines) {
		t.Fatalf("chain under a small byte limit differs from ReadTranscript")
	}
}

// Anchors whose head, cut or count disagree are rejected before any byte is read.
func TestWindowRejectsInvalidAnchorAndLimits(t *testing.T) {
	lines := tailLines(10)
	src := tailSource(lines, "")
	good := prefixAnchor(t, lines, 5)
	if w, _, err := windowAt(src, good, 100, 1<<30); err != nil || len(w.Lines) != 5 {
		t.Fatalf("control anchor failed: lines=%d err=%v", len(w.Lines), err)
	}
	empty := EmptyHead()
	cases := map[string]TranscriptAnchor{
		"zero value":                   {},
		"head hash uppercase":          {Cut: good.Cut, Head: Head{Offset: good.Head.Offset, Records: 5, Hash: strings.ToUpper(good.Head.Hash)}},
		"head offset negative":         {Cut: good.Cut, Head: Head{Offset: -1, Records: 5, Hash: good.Head.Hash}},
		"head hash missing":            {Cut: good.Cut, Head: Head{Offset: good.Head.Offset, Records: 5}},
		"cut hash short":               {Cut: NativeCut{Offset: good.Cut.Offset, Records: 5, Hash: "abc", AdapterVersion: good.Cut.AdapterVersion}, Head: good.Head},
		"cut offset negative":          {Cut: NativeCut{Offset: -1, Records: 5, Hash: good.Cut.Hash, AdapterVersion: good.Cut.AdapterVersion}, Head: good.Head},
		"cut records differ from head": {Cut: NativeCut{Offset: good.Cut.Offset, Records: 4, Hash: good.Cut.Hash, AdapterVersion: good.Cut.AdapterVersion}, Head: good.Head},
		"cut adapter empty":            {Cut: NativeCut{Offset: good.Cut.Offset, Records: 5, Hash: good.Cut.Hash}, Head: good.Head},
		"cut adapter has newline":      {Cut: NativeCut{Offset: good.Cut.Offset, Records: 5, Hash: good.Cut.Hash, AdapterVersion: "a\nb"}, Head: good.Head},
		"empty head with cut offset":   {Cut: NativeCut{Offset: 1, Hash: empty.Hash, AdapterVersion: RecordFormat}, Head: empty},
		"empty head with cut hash":     {Cut: NativeCut{Hash: good.Cut.Hash, AdapterVersion: RecordFormat}, Head: empty},
		"zero records with head hash":  {Cut: NativeCut{Hash: good.Head.Hash, AdapterVersion: RecordFormat}, Head: Head{Hash: good.Head.Hash}},
	}
	for name, bad := range cases {
		w, more, err := ReadTranscriptWindow(context.Background(), strings.NewReader(src), tailAdapter{}, bad, 100, 1<<30)
		if !errors.Is(err, ErrConflict) || more || !reflect.DeepEqual(w, Transcript{}) {
			t.Errorf("%s: more=%v err=%v transcript=%+v, want zero Transcript and ErrConflict", name, more, err, w)
		}
	}
	for _, lim := range []struct {
		records int
		bytes   int64
	}{{0, 1}, {-1, 1}, {1, 0}, {1, -5}} {
		w, more, err := ReadTranscriptWindow(context.Background(), strings.NewReader(src), tailAdapter{}, good, lim.records, lim.bytes)
		if !errors.Is(err, ErrInvalidWindowLimit) || more || !reflect.DeepEqual(w, Transcript{}) {
			t.Errorf("limits %d/%d: more=%v err=%v, want ErrInvalidWindowLimit", lim.records, lim.bytes, more, err)
		}
	}
}

// A canceled context stops the window before it returns a partial result, both before
// the first record and in the middle of the read.
func TestWindowStopsWhenContextIsCanceled(t *testing.T) {
	src := tailSource(tailLines(200), "")
	done, cancel := context.WithCancel(context.Background())
	cancel()
	w, more, err := ReadTranscriptWindow(done, strings.NewReader(src), tailAdapter{}, EmptyAnchor(), 150, 1<<30)
	if !errors.Is(err, context.Canceled) || more || !reflect.DeepEqual(w, Transcript{}) {
		t.Fatalf("pre-canceled: more=%v err=%v", more, err)
	}
	ctx, cancelRead := context.WithCancel(context.Background())
	defer cancelRead()
	w, more, err = ReadTranscriptWindow(ctx, cancelAfterRead{strings.NewReader(src), cancelRead}, tailAdapter{}, EmptyAnchor(), 150, 1<<30)
	if !errors.Is(err, context.Canceled) || more || !reflect.DeepEqual(w, Transcript{}) {
		t.Fatalf("canceled mid-read: more=%v err=%v", more, err)
	}
}

// Invalid records fail the window with the same error as ReadTranscript, including a
// bad record read only as lookahead. Redaction matches the full read.
func TestWindowSharesValidationAndRedaction(t *testing.T) {
	huge := `{"a":"` + strings.Repeat("x", 4<<20) + `"}` + "\n"
	for name, src := range map[string]string{
		"invalid json":    tailSource(tailLines(3), "not-json\n"),
		"oversize record": tailSource(tailLines(3), huge),
	} {
		_, fullErr := ReadTranscript(context.Background(), strings.NewReader(src), tailAdapter{})
		if fullErr == nil {
			t.Fatalf("%s: ReadTranscript accepted bad data", name)
		}
		for _, limit := range []int{3, 10} {
			w, more, err := ReadTranscriptWindow(context.Background(), strings.NewReader(src), tailAdapter{}, EmptyAnchor(), limit, 1<<30)
			if err == nil || err.Error() != fullErr.Error() || more || !reflect.DeepEqual(w, Transcript{}) {
				t.Errorf("%s limit=%d: err=%v, want %v", name, limit, err, fullErr)
			}
		}
	}
	src := tailSource(tailLines(8), "")
	full := mustFull(t, src)
	w, _, err := windowAt(src, EmptyAnchor(), 8, 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf("sk-ant-%020d", 1)
	if !strings.Contains(src, raw) {
		t.Fatal("fixture lost its token")
	}
	if strings.Contains(strings.Join(w.Lines, ""), raw) {
		t.Fatal("window retained an unredacted token")
	}
	if !equalLines(w.Lines, full.Lines) {
		t.Fatal("window lines differ from ReadTranscript")
	}
}
