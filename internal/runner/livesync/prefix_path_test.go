package livesync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// patternBytes returns n bytes that match patternByte at every offset.
func patternBytes(n int64) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = patternByte(int64(i))
	}
	return b
}

// writePatternFile writes size pattern bytes to a new file and returns its path.
func writePatternFile(t *testing.T, size int64) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "native.jsonl")
	if err := os.WriteFile(path, patternBytes(size), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// refHex is the lowercase SHA-256 hex of b, computed without the code under test.
func refHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// legacyPrefixDigest is the read loop PrefixDigest used before it delegated to
// MultiPrefixDigest. It is the reference for the digest and the hash state format.
func legacyPrefixDigest(t *testing.T, path string, n int64) (string, []byte) {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	h := sha256.New()
	buf := make([]byte, 1<<20)
	for done := int64(0); done < n; {
		want := min(int64(len(buf)), n-done)
		read, err := file.Read(buf[:want])
		h.Write(buf[:read])
		done += int64(read)
		if errors.Is(err, io.EOF) && done < n {
			t.Fatalf("legacy reference hit EOF at %d, want %d", done, n)
		}
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
	}
	state, err := h.(encoding.BinaryMarshaler).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil)), state
}

// resumeFromState restores state and hashes the file from offset from to its
// end. A correct state reproduces the digest of the whole file.
func resumeFromState(t *testing.T, path string, state []byte, from int64) string {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	if err := h.(encoding.BinaryUnmarshaler).UnmarshalBinary(state); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(h, io.NewSectionReader(file, from, info.Size()-from)); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// cancelAfter reports context.Canceled from its (limit+1)th call to Err onward.
// MultiPrefixDigest and PrefixDigest check Err before every read, so this cancels
// a call in the middle of a file.
type cancelAfter struct {
	context.Context
	limit int
	calls int
}

func (c *cancelAfter) Err() error {
	c.calls++
	if c.calls > c.limit {
		return context.Canceled
	}
	return nil
}

// hookCtx runs fn once, at its at-th call to Err, and never reports cancellation.
type hookCtx struct {
	context.Context
	at    int
	calls int
	fn    func()
}

func (h *hookCtx) Err() error {
	h.calls++
	if h.calls == h.at {
		h.fn()
	}
	return nil
}

func TestPrefixPathStateMatchesLegacyFormatAtBoundaries(t *testing.T) {
	const size = 2<<20 + 3
	path := writePatternFile(t, size)
	full := refHex(patternBytes(size))
	for _, n := range []int64{0, 1, 1<<20 - 1, 1 << 20, 1<<20 + 1, 2 << 20, size} {
		sum, state, err := PrefixDigest(context.Background(), path, n, size)
		if err != nil {
			t.Fatalf("n=%d: %v", n, err)
		}
		wantSum, wantState := legacyPrefixDigest(t, path, n)
		if sum != wantSum || !bytes.Equal(state, wantState) {
			t.Errorf("n=%d: digest or hash state differs from the legacy format", n)
		}
		if got := resumeFromState(t, path, state, n); got != full {
			t.Errorf("n=%d: resuming from the saved state gives %s, want %s", n, got, full)
		}
	}
}

func TestPrefixPathRefusesBeforeOpeningFile(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent.jsonl")
	ctx := context.Background()
	if _, _, err := PrefixDigest(ctx, missing, 9, 8); !errors.Is(err, ErrPrefixTooLarge) {
		t.Fatalf("n above max: err %v, want ErrPrefixTooLarge without opening the file", err)
	}
	if _, _, err := PrefixDigest(ctx, missing, multiPrefixMaxCut+1, math.MaxInt64); !errors.Is(err, ErrPrefixTooLarge) {
		t.Fatalf("n above 8 GiB: err %v, want ErrPrefixTooLarge", err)
	}
	if _, _, err := PrefixDigest(ctx, missing, -1, 8); !errors.Is(err, ErrPrefixInvalid) {
		t.Fatalf("negative n: err %v, want ErrPrefixInvalid", err)
	}
	if _, _, err := PrefixDigest(ctx, missing, math.MinInt64, math.MaxInt64); !errors.Is(err, ErrPrefixInvalid) {
		t.Fatalf("min int64 n: err %v, want ErrPrefixInvalid", err)
	}
	// n equal to max is admitted, so the call reaches the open and fails there.
	if _, _, err := PrefixDigest(ctx, missing, 8, 8); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("n equal to max must be admitted and reach open, got %v", err)
	}
}

func TestPrefixPathEOFAndEmptySource(t *testing.T) {
	ctx := context.Background()
	empty := writePatternFile(t, 0)
	sum, state, err := PrefixDigest(ctx, empty, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if want := refHex(nil); sum != want || len(state) == 0 {
		t.Errorf("empty cut: digest %s, want %s; state length %d", sum, want, len(state))
	}
	if got, st, err := PrefixDigest(ctx, empty, 1, 1); !errors.Is(err, ErrPrefixShort) || got != "" || st != nil {
		t.Errorf("empty file, n=1: digest %q, state nil=%v, err %v; want ErrPrefixShort with no output", got, st == nil, err)
	}

	path := writePatternFile(t, 1000)
	if got, st, err := PrefixDigest(ctx, path, 1001, 1<<20); !errors.Is(err, ErrPrefixShort) || got != "" || st != nil {
		t.Errorf("n one past EOF: digest %q, state nil=%v, err %v; want ErrPrefixShort with no output", got, st == nil, err)
	}
	sum, _, err = PrefixDigest(ctx, path, 1000, 1<<20)
	if err != nil {
		t.Fatalf("n at exact EOF: %v", err)
	}
	if want := refHex(patternBytes(1000)); sum != want {
		t.Errorf("n at exact EOF: digest %s, want %s", sum, want)
	}
}

func TestPrefixPathCancellation(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	missing := filepath.Join(t.TempDir(), "absent.jsonl")
	if _, _, err := PrefixDigest(canceled, missing, 0, 1<<20); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled before open: err %v, want context.Canceled with no open attempted", err)
	}

	path := writePatternFile(t, 3<<20)
	if sum, st, err := PrefixDigest(canceled, path, 0, 1<<20); !errors.Is(err, context.Canceled) || sum != "" || st != nil {
		t.Errorf("canceled with n=0: digest %q, state nil=%v, err %v; want context.Canceled with no output", sum, st == nil, err)
	}

	// The first Err call is the pre-open check, the second is MultiPrefixDigest's
	// entry check, and the third precedes the first read. The fourth comes after
	// one 1 MiB read, and it must stop the call.
	mid := &cancelAfter{Context: context.Background(), limit: 3}
	if sum, st, err := PrefixDigest(mid, path, 3<<20, 3<<20); !errors.Is(err, context.Canceled) || sum != "" || st != nil {
		t.Fatalf("canceled mid-read: digest %q, state nil=%v, err %v; want context.Canceled with no output", sum, st == nil, err)
	}
	if mid.calls != 4 {
		t.Errorf("ctx checked %d times, want 4: the call must stop at the first check after cancel", mid.calls)
	}
}

func TestPrefixPathsForFileMatchesIndependentSHA256(t *testing.T) {
	const size = 3<<20 + 77
	path := writePatternFile(t, size)
	cuts := []int64{size, 1<<20 + 1, 0, 1 << 20, 1<<20 + 1, 2 << 20, 1}
	got, err := PrefixDigestsForFile(context.Background(), path, cuts, size)
	if err != nil {
		t.Fatal(err)
	}
	if distinct := slices.Compact(slices.Sorted(slices.Values(cuts))); len(got) != len(distinct) {
		t.Fatalf("got %d proofs, want %d distinct cuts", len(got), len(distinct))
	}
	for _, cut := range cuts {
		p, ok := got[cut]
		if !ok {
			t.Fatalf("no proof for cut %d", cut)
		}
		want := wantPrefix(t, cut)
		if p.SHA256 != want.SHA256 || !bytes.Equal(p.Hasher, want.Hasher) {
			t.Errorf("cut %d: proof differs from independent SHA-256", cut)
		}
	}
}

func TestPrefixPathsForFileRefusesBeforeIO(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "absent.jsonl")
	ctx := context.Background()
	if got, err := PrefixDigestsForFile(ctx, missing, []int64{4, 9}, 8); !errors.Is(err, ErrPrefixTooLarge) || got != nil {
		t.Errorf("cut above max: map nil=%v, err %v; want nil map and ErrPrefixTooLarge", got == nil, err)
	}
	if got, err := PrefixDigestsForFile(ctx, missing, []int64{multiPrefixMaxCut + 1}, math.MaxInt64); !errors.Is(err, ErrPrefixTooLarge) || got != nil {
		t.Errorf("cut above 8 GiB: map nil=%v, err %v; want nil map and ErrPrefixTooLarge", got == nil, err)
	}
	if got, err := PrefixDigestsForFile(ctx, missing, []int64{0, -1}, 8); !errors.Is(err, ErrPrefixInvalid) || got != nil {
		t.Errorf("negative cut: map nil=%v, err %v; want nil map and ErrPrefixInvalid", got == nil, err)
	}
	// A cut equal to max is admitted, so the call reaches the open and fails there.
	if got, err := PrefixDigestsForFile(ctx, missing, []int64{8}, 8); !errors.Is(err, os.ErrNotExist) || got != nil {
		t.Errorf("cut equal to max: map nil=%v, err %v; want the admitted call to reach open", got == nil, err)
	}
}

func TestPrefixPathsForFileShortAndCancelReturnNoMap(t *testing.T) {
	path := writePatternFile(t, 1000)
	ctx := context.Background()
	if got, err := PrefixDigestsForFile(ctx, path, []int64{10, 1001}, 1<<20); !errors.Is(err, ErrPrefixShort) || got != nil {
		t.Errorf("cut past EOF: map nil=%v, err %v; want nil map and ErrPrefixShort", got == nil, err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if got, err := PrefixDigestsForFile(canceled, path, []int64{10}, 1<<20); !errors.Is(err, context.Canceled) || got != nil {
		t.Errorf("canceled: map nil=%v, err %v; want nil map and context.Canceled", got == nil, err)
	}
	mid := &cancelAfter{Context: ctx, limit: 2}
	if got, err := PrefixDigestsForFile(mid, path, []int64{10, 1000}, 1<<20); !errors.Is(err, context.Canceled) || got != nil {
		t.Errorf("canceled mid-read: map nil=%v, err %v; want nil map and context.Canceled", got == nil, err)
	}
}

func TestPrefixPathsForFileDetectsChangeDuringRead(t *testing.T) {
	const size = 2 << 20
	cases := []struct {
		name   string
		mutate func(t *testing.T, path string)
		want   error
	}{
		{"no change is not reported", func(*testing.T, string) {}, nil},
		{"file grows during read", func(t *testing.T, path string) { appendFile(t, path, "tail\n") }, ErrPrefixSourceChanged},
		{"mtime moves during read", func(t *testing.T, path string) {
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, info.ModTime(), info.ModTime().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
		}, ErrPrefixSourceChanged},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writePatternFile(t, size)
			// Err call 3 comes after both pre-read checks and before the first read,
			// so the mutation is seen by the streamed bytes and the after-check.
			hook := &hookCtx{Context: context.Background(), at: 3, fn: func() { tc.mutate(t, path) }}
			got, err := PrefixDigestsForFile(hook, path, []int64{1 << 20, size}, size)
			if tc.want == nil {
				if err != nil || len(got) != 2 {
					t.Fatalf("map len %d, err %v; want two proofs and no error", len(got), err)
				}
				return
			}
			if !errors.Is(err, tc.want) || got != nil {
				t.Fatalf("map nil=%v, err %v; want nil map and %v", got == nil, err, tc.want)
			}
		})
	}
}

func TestPrefixPathRestoredTimestampRewriteChangesDigest(t *testing.T) {
	const size = 1<<20 + 17
	path := writePatternFile(t, size)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	mtime := info.ModTime()
	cuts := []int64{4096, 1 << 20, size}
	ctx := context.Background()
	before, err := PrefixDigestsForFile(ctx, path, cuts, size)
	if err != nil {
		t.Fatal(err)
	}
	firstBefore, _, err := PrefixDigest(ctx, path, 4096, size)
	if err != nil {
		t.Fatal(err)
	}

	// Change one byte inside every cut, keep the size, then restore the timestamp.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw[100] ^= 0xff
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	restored, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Size() != size || !restored.ModTime().Equal(mtime) {
		t.Fatalf("setup: size %d mtime %v, want size %d mtime %v", restored.Size(), restored.ModTime(), size, mtime)
	}

	after, err := PrefixDigestsForFile(ctx, path, cuts, size)
	if err != nil {
		t.Fatal(err)
	}
	for _, cut := range cuts {
		if after[cut].SHA256 == before[cut].SHA256 {
			t.Errorf("cut %d: digest unchanged after a same-size rewrite with restored timestamp", cut)
		}
		if want := refHex(raw[:cut]); after[cut].SHA256 != want {
			t.Errorf("cut %d: digest %s, want %s of the rewritten bytes", cut, after[cut].SHA256, want)
		}
	}
	firstAfter, _, err := PrefixDigest(ctx, path, 4096, size)
	if err != nil {
		t.Fatal(err)
	}
	if firstAfter == firstBefore {
		t.Error("PrefixDigest returned the old digest after a same-size rewrite with restored timestamp")
	}
}

func TestPrefixPathsVerifySourceIdentity(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.jsonl")
	b := filepath.Join(dir, "b.jsonl")
	if err := os.WriteFile(a, []byte("same size content\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, []byte("SAME SIZE CONTENT\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	aInfo, err := os.Stat(a)
	if err != nil {
		t.Fatal(err)
	}
	// b matches a in size and modification time. Only file identity differs.
	if err := os.Chtimes(b, aInfo.ModTime(), aInfo.ModTime()); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(a)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	want, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := verifySourceUnchanged(a, file, want); err != nil {
		t.Fatalf("unchanged source: %v", err)
	}
	if err := verifySourceUnchanged(b, file, want); !errors.Is(err, ErrPrefixSourceChanged) {
		t.Errorf("path naming another file with equal size and mtime: err %v, want ErrPrefixSourceChanged", err)
	}
	if err := verifySourceUnchanged(filepath.Join(dir, "gone.jsonl"), file, want); !errors.Is(err, ErrPrefixSourceChanged) {
		t.Errorf("missing path: err %v, want ErrPrefixSourceChanged", err)
	}
}

func TestPrefixPathsForFileWritesNothing(t *testing.T) {
	path := writePatternFile(t, 4096)
	dir := filepath.Dir(path)
	listing := func() []string {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		slices.Sort(names)
		return names
	}
	before := listing()
	ctx := context.Background()
	if _, err := PrefixDigestsForFile(ctx, path, []int64{1, 4096}, 4096); err != nil {
		t.Fatal(err)
	}
	if _, err := PrefixDigestsForFile(ctx, path, []int64{4097}, 4096); !errors.Is(err, ErrPrefixTooLarge) {
		t.Fatalf("oversize: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := PrefixDigestsForFile(canceled, path, []int64{1}, 4096); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled: %v", err)
	}
	if after := listing(); !slices.Equal(before, after) {
		t.Errorf("directory changed: before %v, after %v", before, after)
	}
}
