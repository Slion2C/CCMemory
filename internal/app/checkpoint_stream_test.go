package app

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/agents/claude"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/codecheckpoint"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/contentfs"
)

const (
	streamSessionID = "22222222-2222-4222-8222-222222222222"
	streamCWD       = "/work/stream"
)

// streamRecords writes count Claude transcript records to w. Each record carries pad bytes
// of text. The bytes go out as they are produced, so a large native file is never held in memory.
func streamRecords(w io.Writer, count, pad int) error {
	bw := bufio.NewWriterSize(w, 64<<10)
	for i := 0; i < count; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		raw, err := json.Marshal(map[string]any{
			"type": role, "sessionId": streamSessionID, "cwd": streamCWD, "version": "2.1.316",
			"message": map[string]any{"role": role, "content": fmt.Sprintf("record %06d %s", i, strings.Repeat("x", pad))},
		})
		if err != nil {
			return err
		}
		if _, err := bw.Write(append(raw, '\n')); err != nil {
			return err
		}
	}
	return bw.Flush()
}

// casPath is the location of a CAS object, as the verifier computes it.
func casPath(dataDir, digest string) string {
	return filepath.Join(contentfs.ObjectsDir(dataDir), digest[:2], digest)
}

// putStreamCAS publishes the object that gen writes at its SHA-256 digest. The bytes go to a
// temporary file in the objects directory as gen produces them, so the object is never held
// in memory. It returns the digest and the object size.
func putStreamCAS(t *testing.T, dataDir string, gen func(io.Writer) error) (string, int64) {
	t.Helper()
	root := contentfs.ObjectsDir(dataDir)
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	tmp, err := os.CreateTemp(root, "stream-*.tmp")
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.New()
	err = gen(io.MultiWriter(tmp, h))
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(tmp.Name())
		t.Fatal(err)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	dst := casPath(dataDir, sum)
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	return sum, fi.Size()
}

// putFileCAS streams a file from disk into CAS and returns its digest and size.
func putFileCAS(t *testing.T, dataDir, path string) (string, int64) {
	t.Helper()
	return putStreamCAS(t, dataDir, func(w io.Writer) error {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.Copy(w, f)
		return err
	})
}

// sizeCAS creates a CAS object of the given size under digest. Its bytes are zeros, so its
// digest does not match its content. Tests use it to check size limits before any read.
func sizeCAS(t *testing.T, dataDir, digest string, size int64) {
	t.Helper()
	path := casPath(dataDir, digest)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// flipCASByte replaces one byte of a CAS object in place. The length stays the same, so only
// the checksum changes.
func flipCASByte(t *testing.T, dataDir, digest string, index int, value byte) {
	t.Helper()
	path := casPath(dataDir, digest)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw[index] = value
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// casSnapshot maps every CAS object file to its size and modification time. Directory
// timestamps are left out: Windows updates them for reasons unrelated to object contents.
// Equal snapshots before and after a check show that the check wrote no object.
func casSnapshot(t *testing.T, dataDir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(contentfs.ObjectsDir(dataDir), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		out[p] = fmt.Sprintf("%d@%d", info.Size(), info.ModTime().UnixNano())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// streamFixture is a native package in CAS and the checkpoint that names it.
type streamFixture struct {
	dataDir  string
	copy     lineage.Copy
	cp       lineage.Checkpoint
	mainSHA  string
	mainSize int64
}

// newStreamFixture publishes a Claude package whose main transcript is written by writeMain. The
// checkpoint's cut and head come from the full parser on the same bytes, which is the old golden.
// A transcript the full parser rejects leaves a zero cut, and the verifier must refuse it anyway.
func newStreamFixture(t *testing.T, dataDir string, writeMain func(io.Writer) error) streamFixture {
	t.Helper()
	mainSHA, mainSize := putStreamCAS(t, dataDir, writeMain)
	compSHA := writeCAS(t, dataDir, []byte("{\"type\":\"meta\"}\n"))
	projectDir := claude.EncodeProjectDir(streamCWD)
	m := agentstate.Manifest{
		Format: agentstate.ManifestFormat, Agent: claude.Agent, CLIVersion: "2.1.316",
		NativeSessionID: streamSessionID, SessionKey: sessions.Key(claude.Agent, streamSessionID),
		SourceOS: "linux", SourceCWD: streamCWD, SourceProjectDir: projectDir,
		Files: []agentstate.File{
			{Path: "projects/" + projectDir + "/" + streamSessionID + ".jsonl", Kind: agentstate.KindTranscript, SHA256: mainSHA},
			{Path: "projects/" + projectDir + "/" + streamSessionID + "/subagents/side.jsonl", Kind: agentstate.KindSubagentTranscript, SHA256: compSHA},
		},
		CreatedAt: time.Date(2026, 11, 6, 0, 0, 0, 0, time.UTC),
	}
	raw, err := agentcatalog.Default().StateEngine().MarshalManifest(m)
	if err != nil {
		t.Fatal(err)
	}
	manifestSHA := writeCAS(t, dataDir, raw)
	fx := streamFixture{
		dataDir: dataDir, mainSHA: mainSHA, mainSize: mainSize,
		copy: lineage.Copy{ID: "copy-stream", NativeKey: m.SessionKey},
		cp: lineage.Checkpoint{
			ID: "ckpt-stream", Manifest: manifestSHA, Objects: []string{mainSHA, compSHA},
			Recoverability: "partial", CaptureMode: "live",
		},
	}
	if tr, err := lineage.ReadTranscript(context.Background(), openStreamFile(t, dataDir, mainSHA), claude.Transcript{}); err == nil {
		fx.cp.NativeCut = tr.Cut
		fx.cp.CoversThrough = tr.Heads[len(tr.Heads)-1]
	}
	return fx
}

func openStreamFile(t *testing.T, dataDir, digest string) *os.File {
	t.Helper()
	f, err := os.Open(casPath(dataDir, digest))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

// goldenNativeVerdict is the verifier as it was before streaming, kept as the oracle. It reads
// every object whole and parses the main transcript with the full ReadTranscript.
func goldenNativeVerdict(dataDir string, copyRec lineage.Copy, cp lineage.Checkpoint) error {
	read := func(digest string) ([]byte, error) {
		if !lineage.ValidHash(digest) {
			return nil, lineage.ErrConflict
		}
		raw, err := os.ReadFile(casPath(dataDir, digest))
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(raw)
		if hex.EncodeToString(sum[:]) != digest {
			return nil, fmt.Errorf("checkpoint object checksum mismatch")
		}
		return raw, nil
	}
	raw, err := read(cp.Manifest)
	if err != nil {
		return err
	}
	engine := agentcatalog.Default().StateEngine()
	manifest, err := engine.ReadManifest(raw)
	if err != nil {
		return err
	}
	if manifest.SessionKey != copyRec.NativeKey {
		return lineage.ErrConflict
	}
	adapter, ok := engine.For(manifest.Agent)
	if !ok {
		return lineage.ErrUnsupported
	}
	expected := map[string]bool{}
	for _, digest := range cp.Objects {
		expected[digest] = true
	}
	closure := map[string]bool{}
	for _, file := range manifest.Files {
		closure[file.SHA256] = true
		if !expected[file.SHA256] {
			return lineage.ErrConflict
		}
		raw, err := read(file.SHA256)
		if err != nil {
			return err
		}
		if file.Kind != adapter.MainKind() {
			continue
		}
		for _, transcript := range agentcatalog.Default().Transcripts() {
			if transcript.Name() != manifest.Agent {
				continue
			}
			scan, err := lineage.ReadTranscript(context.Background(), bytes.NewReader(raw), transcript)
			if err != nil {
				return err
			}
			if !scan.Complete || scan.Cut != cp.NativeCut || scan.Heads[len(scan.Heads)-1] != cp.CoversThrough {
				return lineage.ErrCheckpointLag
			}
		}
	}
	if len(expected) != len(closure) {
		return lineage.ErrConflict
	}
	return nil
}

func verdictText(err error) string {
	if err == nil {
		return "accepted"
	}
	return err.Error()
}

// The streamed verifier and the old whole-file verifier must give the same verdict, with the same
// error text, on every variant. Each variant has an expected sentinel or text, so the golden
// comparison cannot pass by agreeing on a wrong answer.
func TestNativeVerifierMatchesOldGoldenAcrossVariants(t *testing.T) {
	valid := func(w io.Writer) error { return streamRecords(w, 20, 16) }
	type variant struct {
		name       string
		write      func(io.Writer) error
		mutate     func(*streamFixture)
		tamper     bool
		expectErr  error
		expectText string
	}
	variants := []variant{
		{name: "valid", write: valid},
		{name: "empty-transcript", write: func(io.Writer) error { return nil }},
		{name: "partial-last-line", write: func(w io.Writer) error {
			if err := valid(w); err != nil {
				return err
			}
			_, err := io.WriteString(w, `{"type":"user"`)
			return err
		}, expectErr: lineage.ErrCheckpointLag},
		{name: "invalid-json-record", write: func(w io.Writer) error {
			if err := streamRecords(w, 3, 16); err != nil {
				return err
			}
			_, err := io.WriteString(w, "not json\n")
			return err
		}, expectText: "native record is not valid JSON"},
		{name: "tampered-keeps-json", write: valid, tamper: true, expectText: "checkpoint object checksum mismatch"},
		{name: "cut-one-byte-short", write: valid, mutate: func(fx *streamFixture) { fx.cp.NativeCut.Offset-- }, expectErr: lineage.ErrCheckpointLag},
		{name: "head-moved", write: valid, mutate: func(fx *streamFixture) { fx.cp.CoversThrough = lineage.EmptyHead() }, expectErr: lineage.ErrCheckpointLag},
		{name: "other-native-key", write: valid, mutate: func(fx *streamFixture) {
			fx.copy.NativeKey = sessions.Key(claude.Agent, "33333333-3333-4333-8333-333333333333")
		}, expectErr: lineage.ErrConflict},
		{name: "object-missing-from-checkpoint", write: valid, mutate: func(fx *streamFixture) { fx.cp.Objects = fx.cp.Objects[:1] }, expectErr: lineage.ErrConflict},
		{name: "extra-object-in-checkpoint", write: valid, mutate: func(fx *streamFixture) {
			fx.cp.Objects = append(fx.cp.Objects, sha256Hex([]byte("extra")))
		}, expectErr: lineage.ErrConflict},
	}
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			dir := t.TempDir()
			fx := newStreamFixture(t, dir, v.write)
			if v.mutate != nil {
				v.mutate(&fx)
			}
			if v.tamper {
				raw, err := os.ReadFile(casPath(dir, fx.mainSHA))
				if err != nil {
					t.Fatal(err)
				}
				at := bytes.Index(raw, []byte("xxxx"))
				if at < 0 {
					t.Fatal("fixture has no padding to tamper with")
				}
				flipCASByte(t, dir, fx.mainSHA, at, 'y')
			}
			ctx := context.Background()
			got := protocolCheckpointVerifier(dir)(ctx, fx.copy, fx.cp)
			want := goldenNativeVerdict(dir, fx.copy, fx.cp)
			if verdictText(got) != verdictText(want) {
				t.Fatalf("streamed verdict %q differs from old golden %q", verdictText(got), verdictText(want))
			}
			switch {
			case v.expectErr != nil:
				if !errors.Is(got, v.expectErr) {
					t.Fatalf("verdict = %v, want %v", got, v.expectErr)
				}
			case v.expectText != "":
				if got == nil || !strings.Contains(got.Error(), v.expectText) {
					t.Fatalf("verdict = %v, want text %q", got, v.expectText)
				}
			default:
				if got != nil {
					t.Fatalf("verdict = %v, want accepted", got)
				}
			}
		})
	}
}

// A 10 MiB native transcript is verified by stream. The cut and head from the stream equal the
// full parser's golden values, and the verifier writes nothing into CAS.
func TestNativeLargeTranscriptStatsMatchOldGolden(t *testing.T) {
	dir := t.TempDir()
	fx := newStreamFixture(t, dir, func(w io.Writer) error { return streamRecords(w, 5000, 2000) })
	if fx.mainSize < 10<<20 {
		t.Fatalf("fixture is %d bytes, want at least 10 MiB", fx.mainSize)
	}
	golden, err := lineage.ReadTranscript(context.Background(), openStreamFile(t, dir, fx.mainSHA), claude.Transcript{})
	if err != nil {
		t.Fatal(err)
	}
	stats, err := lineage.ReadTranscriptStats(context.Background(), openStreamFile(t, dir, fx.mainSHA), claude.Transcript{})
	if err != nil {
		t.Fatal(err)
	}
	if !golden.Complete || !stats.Complete || stats.Cut != golden.Cut || stats.Head != golden.Heads[len(golden.Heads)-1] {
		t.Fatalf("stats %+v disagree with golden cut %+v head %+v", stats, golden.Cut, golden.Heads[len(golden.Heads)-1])
	}
	if golden.Cut.Offset != fx.mainSize {
		t.Fatalf("golden cut covers %d of %d bytes", golden.Cut.Offset, fx.mainSize)
	}
	if fx.cp.NativeCut != golden.Cut || fx.cp.CoversThrough != golden.Heads[len(golden.Heads)-1] {
		t.Fatal("fixture checkpoint was not built from the golden cut")
	}

	before := casSnapshot(t, dir)
	ctx := context.Background()
	if err := protocolCheckpointVerifier(dir)(ctx, fx.copy, fx.cp); err != nil {
		t.Fatalf("streamed verifier refused a valid 10 MiB transcript: %v", err)
	}
	if want := goldenNativeVerdict(dir, fx.copy, fx.cp); want != nil {
		t.Fatalf("old golden refused the same transcript: %v", want)
	}
	short := fx.cp
	short.CoversThrough = lineage.EmptyHead()
	if err := protocolCheckpointVerifier(dir)(ctx, fx.copy, short); !errors.Is(err, lineage.ErrCheckpointLag) {
		t.Fatalf("a head that is not the covered head must lag: %v", err)
	}
	if after := casSnapshot(t, dir); !reflect.DeepEqual(before, after) {
		t.Fatalf("verification changed CAS entries: %s", snapshotDiff(before, after))
	}
}

// snapshotDiff names the CAS entries that differ between two snapshots.
func snapshotDiff(before, after map[string]string) string {
	var diffs []string
	for p, v := range before {
		if w, ok := after[p]; !ok {
			diffs = append(diffs, "removed "+p)
		} else if w != v {
			diffs = append(diffs, fmt.Sprintf("changed %s %s -> %s", p, v, w))
		}
	}
	for p := range after {
		if _, ok := before[p]; !ok {
			diffs = append(diffs, "added "+p)
		}
	}
	return strings.Join(diffs, "; ")
}

// A file that changes after it is opened fails the stream, in either direction.
func TestCASStreamRejectsSizeChangeAfterOpen(t *testing.T) {
	raw := []byte("0123456789abcdef")
	for _, tc := range []struct {
		name   string
		mutate func(t *testing.T, path string)
	}{
		{name: "shrunk", mutate: func(t *testing.T, path string) {
			if err := os.Truncate(path, int64(len(raw))-1); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "grown", mutate: func(t *testing.T, path string) {
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write([]byte("!")); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			digest := writeCAS(t, dir, raw)
			obj, err := openCAS(dir, digest)
			if err != nil {
				t.Fatal(err)
			}
			defer obj.close()
			tc.mutate(t, casPath(dir, digest))
			err = obj.stream(context.Background(), func(r io.Reader) error {
				_, err := io.Copy(io.Discard, r)
				return err
			})
			if !errors.Is(err, lineage.ErrConflict) || !strings.Contains(err.Error(), "changed size") {
				t.Fatalf("stream error = %v, want a size change refusal", err)
			}
		})
	}
}

// A byte flipped in the middle of a metadata or companion object fails its checksum even when
// the object is otherwise valid.
func TestCASStreamRejectsChecksumMismatch(t *testing.T) {
	dir := t.TempDir()
	digest := writeCAS(t, dir, []byte("{\"agent\":\"claude\"}\n"))
	flipCASByte(t, dir, digest, 2, 'X')
	raw, err := casRead(dir, digest)
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") || raw != nil {
		t.Fatalf("casRead of a flipped object = %q, %v; want checksum mismatch", raw, err)
	}
}

// A directory in place of an object, and malformed digests, never reach a read. Digest paths
// cannot leave the objects directory.
func TestCASObjectRefusesDirectoryAndUnsafeDigests(t *testing.T) {
	dir := t.TempDir()
	target := writeCAS(t, dir, []byte("target"))

	asDir := sha256Hex([]byte("directory"))
	if err := os.MkdirAll(casPath(dir, asDir), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, digest := range map[string]string{
		"directory": asDir,
		"uppercase": strings.Repeat("AB", 32),
		"traversal": "../../../etc/passwd",
		"short":     target[:63],
		"empty":     "",
	} {
		if _, err := openCAS(dir, digest); !errors.Is(err, lineage.ErrConflict) {
			t.Fatalf("%s digest %q: openCAS error = %v, want protocol_conflict", name, digest, err)
		}
	}
}

// A symbolic link in place of an object is refused. The test needs symlink privilege, so it is
// skipped on hosts that lack it.
func TestCASObjectRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	target := writeCAS(t, dir, []byte("target"))
	linked := sha256Hex([]byte("linked"))
	if err := os.MkdirAll(filepath.Dir(casPath(dir, linked)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(casPath(dir, target), casPath(dir, linked)); err != nil {
		t.Skipf("symlinks unavailable on this host: %v", err)
	}
	if _, err := openCAS(dir, linked); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("symlink object: openCAS error = %v, want protocol_conflict", err)
	}
}

// The metadata cap is inclusive. A 16 MiB object is read. One byte more is refused by size
// before any buffer is allocated, and the verifier refuses the manifest the same way.
func TestMetadataCapIsCheckedBeforeAllocation(t *testing.T) {
	dir := t.TempDir()
	exact := make([]byte, maxCheckpointMetadataBytes)
	exactDigest := writeCAS(t, dir, exact)
	raw, err := casRead(dir, exactDigest)
	if err != nil || int64(len(raw)) != maxCheckpointMetadataBytes {
		t.Fatalf("a metadata object at the cap must be read: len=%d err=%v", len(raw), err)
	}
	exact = nil
	raw = nil

	over := sha256Hex([]byte("over the cap"))
	sizeCAS(t, dir, over, maxCheckpointMetadataBytes+1)
	if _, err := casRead(dir, over); !errors.Is(err, lineage.ErrConflict) || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("oversize metadata: %v, want refusal by size", err)
	}
	cp := lineage.Checkpoint{ID: "ckpt-over", Manifest: over, CaptureMode: "live", Recoverability: "partial"}
	if err := protocolCheckpointVerifier(dir)(context.Background(), lineage.Copy{}, cp); !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("verifier with oversize manifest: %v, want protocol_conflict", err)
	}
}

// A cancelled context stops a streamed read before it finishes, and the error is the context's.
func TestCASStreamStopsWhenCancelled(t *testing.T) {
	dir := t.TempDir()
	digest, size := putStreamCAS(t, dir, func(w io.Writer) error { return streamRecords(w, 5000, 2000) })
	obj, err := openCAS(dir, digest)
	if err != nil {
		t.Fatal(err)
	}
	defer obj.close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var seen int64
	err = obj.stream(ctx, func(r io.Reader) error {
		buf := make([]byte, 32<<10)
		for {
			n, err := r.Read(buf)
			seen += int64(n)
			if seen >= 1<<20 {
				cancel()
			}
			if err == io.EOF {
				return nil
			}
			if err != nil {
				return err
			}
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("stream error = %v, want context.Canceled", err)
	}
	if seen >= size {
		t.Fatalf("stream read %d of %d bytes after cancellation", seen, size)
	}
}

// A cancelled verifier reports the context error. It does not turn the cancellation into a
// protocol conflict.
func TestCheckpointVerifierReportsCancellationNotConflict(t *testing.T) {
	dir := t.TempDir()
	fx := newStreamFixture(t, dir, func(w io.Writer) error { return streamRecords(w, 20, 16) })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := protocolCheckpointVerifier(dir)(ctx, fx.copy, fx.cp)
	if !errors.Is(err, context.Canceled) || errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("native verifier with a cancelled context: %v", err)
	}

	binding := forgedCodeBinding(t, dir, codecheckpoint.Manifest{
		CheckpointID: "ckpt-cancel", SnapshotSHA: "snap", TreeSHA: "tree",
		BundleFile: "ckpt-cancel.bundle", ExcludeRules: "builtin", SourceHEAD: "head",
	}, []byte("not a bundle"))
	err = verifyCodeBindingContext(ctx, dir, lineage.Checkpoint{ID: "ckpt-cancel", Code: binding})
	if !errors.Is(err, context.Canceled) || errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("code verifier with a cancelled context: %v", err)
	}
}

// verified stays refused on large native evidence and a real code package. The production hub
// verifier also refuses it, because no test hook is installed in this test.
func TestVerifiedStaysRefusedWithLargeNativeAndRealCode(t *testing.T) {
	dir := t.TempDir()
	fx := newStreamFixture(t, dir, func(w io.Writer) error { return streamRecords(w, 5000, 2000) })
	binding := streamCodePackage(t, dir, makeGitRepo(t), fx.cp.ID)
	fx.cp.Recoverability = "verified"
	fx.cp.Code = binding

	ctx := context.Background()
	if err := protocolCheckpointVerifier(dir)(ctx, fx.copy, fx.cp); !errors.Is(err, lineage.ErrUnsupported) {
		t.Fatalf("verified with sound code and native evidence must stay refused: %v", err)
	}
	if testVerifierFactory != nil {
		t.Fatal("a test hook is still installed")
	}
	if err := hubCheckpointVerifier(dir)(ctx, fx.copy, fx.cp); !errors.Is(err, lineage.ErrUnsupported) {
		t.Fatalf("hub verifier must refuse verified: %v", err)
	}
	fx.cp.Code = nil
	if err := protocolCheckpointVerifier(dir)(ctx, fx.copy, fx.cp); !errors.Is(err, lineage.ErrUnsupported) {
		t.Fatalf("verified without code evidence must be refused: %v", err)
	}
}

// streamGitRepo commits one random file of size bytes to a new Git worktree. Random bytes do not
// compress, so the bundle is close to the file size.
func streamGitRepo(t *testing.T, size int64) string {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.email=t@example.test", "-c", "user.name=t"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q")
	f, err := os.Create(filepath.Join(dir, "large.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(f, rand.Reader, size); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	git("add", "large.bin")
	git("commit", "-q", "-m", "init")
	return dir
}

// streamCodePackage captures repo as a real codecheckpoint package. It publishes the manifest and
// the bundle to CAS by streaming the files, and returns the binding that names them.
func streamCodePackage(t *testing.T, dataDir, repo, checkpointID string) *lineage.CodeBinding {
	t.Helper()
	pkg, err := codecheckpoint.Capture(context.Background(), codecheckpoint.CaptureRequest{
		SourceRoot: repo, OutputDir: t.TempDir(), CheckpointID: checkpointID,
	})
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	manifestSHA, _ := putFileCAS(t, dataDir, pkg.ManifestPath)
	bundleSHA, _ := putFileCAS(t, dataDir, pkg.BundlePath)
	m := pkg.Manifest
	return &lineage.CodeBinding{
		SnapshotSHA: m.SnapshotSHA, TreeSHA: m.TreeSHA, ManifestSHA256: manifestSHA,
		BundleSHA256: bundleSHA, SourceHEAD: m.SourceHEAD, AdapterVersion: "test",
		ExcludeRules: m.ExcludeRules, CheckpointID: checkpointID,
	}
}

// forgedCodeBinding publishes manifest m and a bundle with the given bytes. The bundle need not
// be a Git bundle, so the binding is internally consistent but its evidence is not real.
func forgedCodeBinding(t *testing.T, dataDir string, m codecheckpoint.Manifest, bundle []byte) *lineage.CodeBinding {
	t.Helper()
	bundleSHA := writeCAS(t, dataDir, bundle)
	m.BundleSHA256 = bundleSHA
	manifestSHA := writeCAS(t, dataDir, mustJSON(t, m))
	return &lineage.CodeBinding{
		SnapshotSHA: m.SnapshotSHA, TreeSHA: m.TreeSHA, ManifestSHA256: manifestSHA,
		BundleSHA256: bundleSHA, SourceHEAD: m.SourceHEAD, AdapterVersion: "test",
		ExcludeRules: m.ExcludeRules, CheckpointID: m.CheckpointID,
	}
}

// useTempDir points every temporary-directory variable at a fresh directory and returns it.
func useTempDir(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("TMP", tmp)
	t.Setenv("TEMP", tmp)
	t.Setenv("TMPDIR", tmp)
	return tmp
}

func requireNoTempLeft(t *testing.T, tmp string) {
	t.Helper()
	entries, err := os.ReadDir(tmp)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("failed verification left temporary entries: %v", names)
	}
}

// A real 10 MiB code package verifies by streaming. The bundle is staged in a private copy, the
// wrapper and the context-aware check agree, and CAS is not written.
func TestCodeBindingLargeBundleStreamsAndVerifies(t *testing.T) {
	dir := t.TempDir()
	binding := streamCodePackage(t, dir, streamGitRepo(t, 10<<20), "ckpt-large")
	cp := lineage.Checkpoint{ID: "ckpt-large", Recoverability: "verified", Code: binding}
	before := casSnapshot(t, dir)
	if err := verifyCodeBindingContext(context.Background(), dir, cp); err != nil {
		t.Fatalf("a real 10 MiB package must verify by streaming: %v", err)
	}
	if err := verifyCodeBinding(dir, cp); err != nil {
		t.Fatalf("the compatibility wrapper must agree: %v", err)
	}
	if after := casSnapshot(t, dir); !reflect.DeepEqual(before, after) {
		t.Fatal("code verification changed CAS entries")
	}
}

// A bundle whose bytes differ from the digest is refused while it is being staged, and the staging
// directory is gone afterwards.
func TestCodeBindingTamperedBundleLeavesNoTemporaryFiles(t *testing.T) {
	dir := t.TempDir()
	binding := streamCodePackage(t, dir, makeGitRepo(t), "ckpt-tamper")
	flipCASByte(t, dir, binding.BundleSHA256, 1, 'Z')
	tmp := useTempDir(t)
	err := verifyCodeBindingContext(context.Background(), dir, lineage.Checkpoint{ID: "ckpt-tamper", Code: binding})
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("tampered bundle must fail its checksum: %v", err)
	}
	requireNoTempLeft(t, tmp)
}

// Bytes that are not a Git bundle, named by a consistent manifest, are refused by Verify. Its
// temporary work and the staging directory are both removed.
func TestCodeBindingNonBundleLeavesNoTemporaryFiles(t *testing.T) {
	dir := t.TempDir()
	m := codecheckpoint.Manifest{
		CheckpointID: "ckpt-forged", SnapshotSHA: sha256Hex([]byte("s")), TreeSHA: sha256Hex([]byte("t")),
		BundleFile: "ckpt-forged.bundle", ExcludeRules: "builtin", SourceHEAD: sha256Hex([]byte("h")),
	}
	binding := forgedCodeBinding(t, dir, m, []byte("git bundle bytes"))
	tmp := useTempDir(t)
	err := verifyCodeBindingContext(context.Background(), dir, lineage.Checkpoint{ID: "ckpt-forged", Code: binding})
	if !errors.Is(err, lineage.ErrConflict) {
		t.Fatalf("a non-bundle payload must be refused: %v", err)
	}
	requireNoTempLeft(t, tmp)
}

// A bundle file name must stay inside the private directory and must not replace the manifest.
func TestCodeBindingRefusesUnsafeBundleNames(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"", "manifest.json", "..", "../escape.bundle", "sub/x.bundle"} {
		m := codecheckpoint.Manifest{
			CheckpointID: "ckpt-name", SnapshotSHA: sha256Hex([]byte("s")), TreeSHA: sha256Hex([]byte("t")),
			BundleFile: name, ExcludeRules: "builtin", SourceHEAD: sha256Hex([]byte("h")),
		}
		binding := forgedCodeBinding(t, dir, m, []byte("bundle"))
		err := verifyCodeBindingContext(context.Background(), dir, lineage.Checkpoint{ID: "ckpt-name", Code: binding})
		if !errors.Is(err, lineage.ErrConflict) {
			t.Fatalf("bundle name %q: %v, want protocol_conflict", name, err)
		}
	}
}

// A code manifest over the cap is refused before it is read, and no staging directory is made.
func TestCodeManifestOverCapRefusedBeforeRead(t *testing.T) {
	dir := t.TempDir()
	bundleSHA := writeCAS(t, dir, []byte("bundle"))
	manifestSHA := sha256Hex([]byte("oversize manifest"))
	sizeCAS(t, dir, manifestSHA, maxCheckpointMetadataBytes+1)
	binding := &lineage.CodeBinding{
		SnapshotSHA: "snap", TreeSHA: "tree", ManifestSHA256: manifestSHA, BundleSHA256: bundleSHA,
		AdapterVersion: "test", ExcludeRules: "builtin", CheckpointID: "ckpt-big",
	}
	tmp := useTempDir(t)
	err := verifyCodeBindingContext(context.Background(), dir, lineage.Checkpoint{ID: "ckpt-big", Code: binding})
	if !errors.Is(err, lineage.ErrConflict) || !strings.Contains(err.Error(), "limit") {
		t.Fatalf("oversize code manifest: %v, want refusal by size", err)
	}
	requireNoTempLeft(t, tmp)
}

// verified is refused by the production verifier with a checkpoint whose code evidence is sound.
// The label alone never authorizes resume, so this stays a refusal.
func TestCodeBindingOnlyNeverAuthorizesVerifiedResume(t *testing.T) {
	dir := t.TempDir()
	binding := streamCodePackage(t, dir, makeGitRepo(t), "ckpt-only")
	cp := lineage.Checkpoint{ID: "ckpt-only", Recoverability: "verified", Code: binding, CaptureMode: "live"}
	err := protocolCheckpointVerifier(dir)(context.Background(), lineage.Copy{}, cp)
	if !errors.Is(err, lineage.ErrUnsupported) {
		t.Fatalf("a sound binding must not authorize verified: %v", err)
	}
}

// sha256Hex is the lowercase hex SHA-256 of raw, for test fixtures.
func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
