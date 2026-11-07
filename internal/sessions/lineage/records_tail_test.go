package lineage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"

	"agentrepo/internal/sessions"
)

// tailAdapter imitates Claude/Codex style native records: user and assistant lines
// decode to messages, every other type (system, tool status) decodes to nothing, which
// covers the messages==nil branch.
type tailAdapter struct{}

func (tailAdapter) Name() string                    { return "tail-test" }
func (tailAdapter) RootDir(home string) string      { return home }
func (tailAdapter) Match(string) bool               { return false }
func (tailAdapter) Titles(string) map[string]string { return nil }
func (tailAdapter) Inspect(string, int64) (sessions.TranscriptInfo, []sessions.Warning, error) {
	return sessions.TranscriptInfo{}, nil, nil
}
func (tailAdapter) ResumeArgs(string) []string { return nil }
func (tailAdapter) Decode(line []byte) ([]sessions.Message, []sessions.Warning) {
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

// tailLines builds n deterministic native records: user turns, assistant turns with a
// token to redact and multi-byte text, and status records that produce no message.
func tailLines(n int) []string {
	out := make([]string, 0, n)
	for i := 0; i < n; i++ {
		var line string
		switch i % 4 {
		case 0:
			line = fmt.Sprintf(`{"type":"user","message":{"role":"user","content":"问题 %d"}}`, i)
		case 1:
			line = fmt.Sprintf(`{"type":"assistant","message":{"role":"assistant","content":"回答 %d token=sk-ant-%020d"}}`, i, i)
		case 2:
			line = fmt.Sprintf(`{"type":"system","note":"状态 %d"}`, i)
		default:
			line = fmt.Sprintf(`{"payload":{"n":%d,"padding":"%s"}}`, i, strings.Repeat("p", i%7*40))
		}
		out = append(out, line+"\n")
	}
	return out
}

func tailSource(lines []string, partial string) string { return strings.Join(lines, "") + partial }

func mustFull(t *testing.T, src string) Transcript {
	t.Helper()
	full, err := ReadTranscript(context.Background(), strings.NewReader(src), tailAdapter{})
	if err != nil {
		t.Fatal(err)
	}
	return full
}

func readTail(src string, hub Head) (Transcript, error) {
	return ReadTranscriptTail(context.Background(), strings.NewReader(src), tailAdapter{}, hub)
}

// TestTranscriptRefactorGolden pins the output from before the per-record handling was
// shared. The constants come from the pre-refactor ReadTranscript; any byte difference
// would desynchronize incremental cursors and Hub chain heads.
func TestTranscriptRefactorGolden(t *testing.T) {
	const (
		goldenCut  = "{Offset:3540 Records:40 Hash:878d54a910212d02a982a3e384fda275a2f204c47aae59e7683bc34087f83b5b AdapterVersion:agentrepo-display-v1}"
		goldenHead = "{Offset:1604 Records:40 Hash:275030cbc37187b3b41a5c68457a63e4be4b81a7aec45515150c740771df3eef}"
	)
	full := mustFull(t, tailSource(tailLines(40), ""))
	last := full.Heads[len(full.Heads)-1]
	if got := fmt.Sprintf("%+v", full.Cut); got != goldenCut {
		t.Fatalf("cut = %s\nwant  %s", got, goldenCut)
	}
	if got := fmt.Sprintf("%+v", last); got != goldenHead {
		t.Fatalf("head = %s\nwant   %s", got, goldenHead)
	}
	if len(full.Lines) != 40 || len(full.Heads) != 41 || !full.Complete || full.Base != (Head{}) {
		t.Fatalf("shape lines=%d heads=%d complete=%v base=%+v", len(full.Lines), len(full.Heads), full.Complete, full.Base)
	}
}

// Wherever the hub sits (start, middle, end), Tail must equal Full byte for byte at the
// matching indexes and satisfy the FlushCanonical convention
// Heads[hub.Records-Base.Records] == hub.
func TestTailMatchesFullAtEveryHubPosition(t *testing.T) {
	const n = 30
	for _, partial := range []string{"", `{"type":"user","message":{"role":"user","con`} {
		src := tailSource(tailLines(n), partial)
		full := mustFull(t, src)
		if full.Complete != (partial == "") {
			t.Fatalf("fixture Complete=%v for partial=%q", full.Complete, partial)
		}
		for k := 0; k <= n; k++ {
			hub := full.Heads[k]
			tail, err := readTail(src, hub)
			if err != nil {
				t.Fatalf("partial=%q hub=%d: %v", partial, k, err)
			}
			if k == 0 {
				if !reflect.DeepEqual(tail, full) {
					t.Fatalf("hub=EmptyHead must equal ReadTranscript:\n tail=%+v\n full=%+v", tail, full)
				}
				continue
			}
			if tail.Base != hub {
				t.Fatalf("hub=%d: base = %+v, want hub", k, tail.Base)
			}
			if len(tail.Lines) != n-k || len(tail.Heads) != n-k+1 {
				t.Fatalf("hub=%d: lines=%d heads=%d, want %d/%d", k, len(tail.Lines), len(tail.Heads), n-k, n-k+1)
			}
			for i, line := range tail.Lines {
				if line != full.Lines[k+i] {
					t.Fatalf("hub=%d: Lines[%d] = %q, want %q", k, i, line, full.Lines[k+i])
				}
			}
			for i, head := range tail.Heads {
				if head != full.Heads[k+i] {
					t.Fatalf("hub=%d: Heads[%d] = %+v, want %+v", k, i, head, full.Heads[k+i])
				}
			}
			if tail.Cut != full.Cut {
				t.Fatalf("hub=%d: cut = %+v, want %+v", k, tail.Cut, full.Cut)
			}
			if tail.Complete != full.Complete {
				t.Fatalf("hub=%d: complete = %v, want %v", k, tail.Complete, full.Complete)
			}
			if rel := hub.Records - tail.Base.Records; tail.Heads[rel] != hub {
				t.Fatalf("hub=%d: Heads[%d] is not the hub", k, rel)
			}
		}
	}
}

// A hub at the end of the source leaves no new records, so Heads holds only the hub.
// An unterminated last line is not a record.
func TestTailAtSourceEndHasNoRecords(t *testing.T) {
	src := tailSource(tailLines(8), `{"type":"user"`)
	full := mustFull(t, src)
	hub := full.Heads[len(full.Heads)-1]
	tail, err := readTail(src, hub)
	if err != nil {
		t.Fatal(err)
	}
	if len(tail.Lines) != 0 || len(tail.Heads) != 1 || tail.Heads[0] != hub || tail.Base != hub {
		t.Fatalf("tail at end: %+v", tail)
	}
	if tail.Complete || tail.Cut != full.Cut {
		t.Fatalf("an unfinished last line must keep Complete=false with the full cut: %+v vs %+v", tail, full)
	}
}

// A Tail result can be continued with ExtendTranscript and then equals a direct Tail of
// the longer source.
func TestTailResultCanBeExtended(t *testing.T) {
	lines := tailLines(30)
	short := tailSource(lines[:20], "")
	long := tailSource(lines, "")
	hub := mustFull(t, short).Heads[10]
	tail, err := readTail(short, hub)
	if err != nil {
		t.Fatal(err)
	}
	extended, err := ExtendTranscript(context.Background(), strings.NewReader(tailSource(lines[20:], "")), tailAdapter{}, tail)
	if err != nil {
		t.Fatal(err)
	}
	want, err := readTail(long, hub)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(extended, want) {
		t.Fatalf("extended tail differs from a direct tail of the longer source")
	}
}

func TestTailRejectsHubThatIsNotOnTheChain(t *testing.T) {
	src := tailSource(tailLines(20), "")
	full := mustFull(t, src)
	hub := full.Heads[10]
	other := mustFull(t, tailSource(append(append([]string{}, tailLines(5)...), `{"type":"user","message":{"role":"user","content":"另一条"}}`+"\n"), "")).Heads[6]
	cases := map[string]Head{
		"hash differs":       {Offset: hub.Offset, Records: hub.Records, Hash: full.Heads[9].Hash},
		"offset differs":     {Offset: hub.Offset + 1, Records: hub.Records, Hash: hub.Hash},
		"records differ":     {Offset: hub.Offset, Records: hub.Records - 1, Hash: hub.Hash},
		"forked history":     other,
		"head of a later k":  {Offset: full.Heads[11].Offset, Records: 10, Hash: hub.Hash},
		"zero value":         {},
		"records, no hash":   {Offset: hub.Offset, Records: hub.Records},
		"empty-hash records": {Records: 3, Hash: EmptyHead().Hash},
		"negative offset":    {Offset: -1, Records: hub.Records, Hash: hub.Hash},
		"uppercase hash":     {Offset: hub.Offset, Records: hub.Records, Hash: strings.ToUpper(hub.Hash)},
	}
	for name, bad := range cases {
		tail, err := readTail(src, bad)
		if !errors.Is(err, ErrConflict) {
			t.Errorf("%s: err = %v, want ErrConflict", name, err)
		}
		if !reflect.DeepEqual(tail, Transcript{}) {
			t.Errorf("%s: a failed tail must return the zero Transcript, got %+v", name, tail)
		}
	}
}

// A local file that rewrote the Hub-confirmed prefix (same count, different content) must
// conflict instead of returning a tail built on the wrong history.
func TestTailRejectsRewrittenPrefix(t *testing.T) {
	lines := tailLines(20)
	hub := mustFull(t, tailSource(lines, "")).Heads[12]
	rewritten := append([]string{}, lines...)
	rewritten[3] = `{"type":"user","message":{"role":"user","content":"被改写"}}` + "\n"
	if _, err := readTail(tailSource(rewritten, ""), hub); !errors.Is(err, ErrConflict) {
		t.Fatalf("rewritten prefix: err = %v, want ErrConflict", err)
	}
	// Changing only records after the hub does not affect the prefix proof.
	suffix := append([]string{}, lines...)
	suffix[15] = `{"type":"user","message":{"role":"user","content":"尾部不同"}}` + "\n"
	if _, err := readTail(tailSource(suffix, ""), hub); err != nil {
		t.Fatalf("a changed suffix must not conflict: %v", err)
	}
}

func TestTailRejectsHubAheadOfSource(t *testing.T) {
	lines := tailLines(12)
	longer := mustFull(t, tailSource(tailLines(20), ""))
	for name, src := range map[string]string{
		"fewer complete records": tailSource(lines, ""),
		"partial last line only": tailSource(lines[:11], strings.TrimSuffix(lines[11], "\n")),
		"empty source":           "",
	} {
		tail, err := readTail(src, longer.Heads[15])
		if !errors.Is(err, ErrConflict) || !reflect.DeepEqual(tail, Transcript{}) {
			t.Errorf("%s: tail=%+v err=%v, want zero Transcript and ErrConflict", name, tail, err)
		}
	}
	// A hub one record ahead is still ahead.
	full := mustFull(t, tailSource(lines, ""))
	ahead, _ := Advance(full.Heads[12], []string{`{"messages":[]}` + "\n"})
	if _, err := readTail(tailSource(lines, ""), ahead); !errors.Is(err, ErrConflict) {
		t.Fatalf("hub one record ahead: err = %v, want ErrConflict", err)
	}
}

func TestTailEmptySourceWithEmptyHub(t *testing.T) {
	tail, err := readTail("", EmptyHead())
	if err != nil {
		t.Fatal(err)
	}
	if want := mustFull(t, ""); !reflect.DeepEqual(tail, want) {
		t.Fatalf("empty source: %+v, want %+v", tail, want)
	}
}

// The lengths prove the records before the hub were dropped; the capacity bound proves
// the skipped prefix did not linger in the slices either.
func TestTailDoesNotRetainThePrefix(t *testing.T) {
	const total, after = 3000, 7
	src := tailSource(tailLines(total), "")
	full := mustFull(t, src)
	hub := full.Heads[total-after]
	tail, err := readTail(src, hub)
	if err != nil {
		t.Fatal(err)
	}
	if len(tail.Lines) != after || len(tail.Heads) != after+1 {
		t.Fatalf("lines=%d heads=%d, want %d/%d", len(tail.Lines), len(tail.Heads), after, after+1)
	}
	if cap(tail.Lines) > 16 || cap(tail.Heads) > 16 {
		t.Fatalf("slices carry capacity from the skipped prefix: cap(lines)=%d cap(heads)=%d", cap(tail.Lines), cap(tail.Heads))
	}
}

func TestStatsMatchFull(t *testing.T) {
	for name, src := range map[string]string{
		"empty":          "",
		"one record":     tailSource(tailLines(1), ""),
		"many":           tailSource(tailLines(60), ""),
		"unfinished end": tailSource(tailLines(9), `{"type":"assistant","mess`),
		"only partial":   `{"type":"assistant"`,
	} {
		full := mustFull(t, src)
		stats, err := ReadTranscriptStats(context.Background(), strings.NewReader(src), tailAdapter{})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		want := TranscriptStats{Cut: full.Cut, Head: full.Heads[len(full.Heads)-1], Complete: full.Complete}
		if stats != want {
			t.Errorf("%s: stats = %+v, want %+v", name, stats, want)
		}
	}
}

// All three readers must judge bad data alike: invalid JSON and oversize records fail
// with the same error.
func TestReadersShareValidation(t *testing.T) {
	huge := `{"a":"` + strings.Repeat("x", 4<<20) + `"}` + "\n"
	for name, src := range map[string]string{
		"invalid json":     tailSource(tailLines(3), "not-json\n"),
		"oversize record":  tailSource(tailLines(3), huge),
		"unterminated big": tailSource(tailLines(3), strings.Repeat("y", 4<<20+1)),
	} {
		_, fullErr := ReadTranscript(context.Background(), strings.NewReader(src), tailAdapter{})
		if fullErr == nil {
			t.Fatalf("%s: ReadTranscript accepted bad data", name)
		}
		_, tailErr := readTail(src, EmptyHead())
		_, statsErr := ReadTranscriptStats(context.Background(), strings.NewReader(src), tailAdapter{})
		if tailErr == nil || tailErr.Error() != fullErr.Error() || errors.Is(tailErr, ErrConflict) {
			t.Errorf("%s: tail err = %v, want %v", name, tailErr, fullErr)
		}
		if statsErr == nil || statsErr.Error() != fullErr.Error() {
			t.Errorf("%s: stats err = %v, want %v", name, statsErr, fullErr)
		}
	}
}

// cancelAfterRead cancels the context after the first read, imitating a cancel mid-parse.
type cancelAfterRead struct {
	io.Reader
	cancel context.CancelFunc
}

func (c cancelAfterRead) Read(p []byte) (int, error) {
	n, err := c.Reader.Read(p)
	c.cancel()
	return n, err
}

func TestReadersStopWhenContextIsCanceled(t *testing.T) {
	src := tailSource(tailLines(200), "")
	hub := mustFull(t, src).Heads[100]

	done, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := ReadTranscriptTail(done, strings.NewReader(src), tailAdapter{}, hub); !errors.Is(err, context.Canceled) {
		t.Fatalf("tail with a canceled context: %v", err)
	}
	if st, err := ReadTranscriptStats(done, strings.NewReader(src), tailAdapter{}); !errors.Is(err, context.Canceled) || st != (TranscriptStats{}) {
		t.Fatalf("stats with a canceled context: %+v %v", st, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	tail, err := ReadTranscriptTail(ctx, cancelAfterRead{strings.NewReader(src), cancel}, tailAdapter{}, hub)
	if !errors.Is(err, context.Canceled) || !reflect.DeepEqual(tail, Transcript{}) {
		t.Fatalf("tail canceled mid-read: %+v %v", tail, err)
	}
	ctx, cancel = context.WithCancel(context.Background())
	if st, err := ReadTranscriptStats(ctx, cancelAfterRead{strings.NewReader(src), cancel}, tailAdapter{}); !errors.Is(err, context.Canceled) || st != (TranscriptStats{}) {
		t.Fatalf("stats canceled mid-read: %+v %v", st, err)
	}
}

type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }

func TestReadersSurfaceSourceErrors(t *testing.T) {
	boom := errors.New("磁盘读取失败")
	if _, err := ReadTranscriptTail(context.Background(), failingReader{boom}, tailAdapter{}, EmptyHead()); !errors.Is(err, boom) {
		t.Fatalf("tail: %v", err)
	}
	if _, err := ReadTranscriptStats(context.Background(), failingReader{boom}, tailAdapter{}); !errors.Is(err, boom) {
		t.Fatalf("stats: %v", err)
	}
}
