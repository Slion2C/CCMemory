package hubclient

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// countCtx reports cancellation from its cancelAt-th Err call on. The streaming
// hash checks Err before each 1 MiB read, so this cancels between two reads.
type countCtx struct {
	context.Context
	calls    int
	cancelAt int
}

func (c *countCtx) Err() error {
	c.calls++
	if c.calls >= c.cancelAt {
		return context.Canceled
	}
	return nil
}

// editSameSizeKeepMtime changes one byte in place and restores the mtime, so
// only a rehash can see the change.
func editSameSizeKeepMtime(t *testing.T, path string, mtime time.Time) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte{'X'}, 0); err != nil {
		_ = file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

// replaceSameBytes swaps in a new file with the same bytes and mtime, so only
// the file identity changes.
func replaceSameBytes(t *testing.T, path string, data []byte, mtime time.Time) {
	t.Helper()
	tmp := path + ".new"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tmp, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareFrozenBlobHonorsCancellation(t *testing.T) {
	data := stepPattern(3 << 20)
	path := writeBlobPayload(t, data)
	digest := blobDigest(data)
	size := int64(len(data))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if proof, err := PrepareFrozenBlob(ctx, path, digest, size); !errors.Is(err, context.Canceled) || proof != nil {
		t.Fatalf("pre-cancelled: proof=%v err=%v", proof, err)
	}
	// Calls: one before the hash, then one before each 1 MiB read. The third
	// call cancels, so the hash stops after the first read.
	mid := &countCtx{Context: context.Background(), cancelAt: 3}
	if proof, err := PrepareFrozenBlob(mid, path, digest, size); !errors.Is(err, context.Canceled) || proof != nil {
		t.Fatalf("cancelled mid-hash: proof=%v err=%v", proof, err)
	}
}

func TestPrepareFrozenBlobChecksDigestSizeAndBounds(t *testing.T) {
	data := []byte("0123456789")
	path := writeBlobPayload(t, data)
	digest := blobDigest(data)
	size := int64(len(data))
	for _, tc := range []struct {
		name   string
		digest string
		size   int64
		want   error
	}{
		{"digest differs", blobDigest([]byte("other")), size, ErrBlobFileMismatch},
		{"size differs", digest, size + 1, ErrBlobFileMismatch},
		{"malformed digest", "not-hex", size, ErrBlobProofInvalid},
		{"negative size", digest, -1, ErrBlobProofInvalid},
		{"size over hub limit", digest, blobHubMaxObjectBytes + 1, ErrBlobProofInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proof, err := PrepareFrozenBlob(context.Background(), path, tc.digest, tc.size)
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
			if proof != nil {
				t.Fatal("returned a proof for a rejected file")
			}
		})
	}
}

func TestPrepareFrozenBlobRefusesNonRegularAndSymlinkLeaves(t *testing.T) {
	data := []byte("0123456789")
	target := writeBlobPayload(t, data)
	digest := blobDigest(data)
	size := int64(len(data))
	dir := t.TempDir()
	ctx := context.Background()

	if proof, err := PrepareFrozenBlob(ctx, dir, digest, size); !errors.Is(err, ErrBlobProofInvalid) || proof != nil {
		t.Fatalf("directory: proof=%v err=%v", proof, err)
	}
	if _, err := PrepareFrozenBlob(ctx, filepath.Join(dir, "absent"), digest, size); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing: %v", err)
	}
	link := filepath.Join(dir, "leaf-link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if proof, err := PrepareFrozenBlob(ctx, link, digest, size); !errors.Is(err, ErrBlobProofInvalid) || proof != nil {
		t.Fatalf("symlink leaf: proof=%v err=%v", proof, err)
	}
}

func TestUploadStepSealedProofSendsOneInitAndExactBytes(t *testing.T) {
	data := stepPattern(23)
	path := writeBlobPayload(t, data)
	digest := blobDigest(data)
	size := int64(len(data))
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	proof, err := PrepareFrozenBlob(context.Background(), path, digest, size)
	if err != nil {
		t.Fatal(err)
	}
	f := &stepFake{}
	client := newStepFakeClient(t, f)
	client.PreparedFile = proof
	stepUntilDone(t, client, path, data, meta, BlobUploadCursor{})

	var inits int
	var sent []byte
	for _, w := range f.snapshot() {
		switch {
		case w.method == http.MethodPost && w.path == "/api/hub/blob-uploads":
			inits++
		case w.method == http.MethodPut:
			sent = append(sent, w.body...)
		}
	}
	if inits != 1 {
		t.Fatalf("init requests = %d, want 1", inits)
	}
	if !bytes.Equal(sent, data) {
		t.Fatalf("parts carried %d bytes, want the %d frozen bytes", len(sent), len(data))
	}
}

func TestUploadStepSealedProofSkipsInitHashWhileDefaultInitRehashes(t *testing.T) {
	data := []byte("0123456789")
	path := writeBlobPayload(t, data)
	digest := blobDigest(data)
	size := int64(len(data))
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	ctx := context.Background()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	proof, err := PrepareFrozenBlob(ctx, path, digest, size)
	if err != nil {
		t.Fatal(err)
	}
	// Size, identity and mtime still match, so only a rehash can see the edit.
	editSameSizeKeepMtime(t, path, info.ModTime())

	defaultFake := &stepFake{}
	if _, _, err := newStepFakeClient(t, defaultFake).UploadStep(ctx, path, digest, size, meta, BlobUploadCursor{}); !errors.Is(err, ErrBlobFileMismatch) {
		t.Fatalf("default init on edited file: %v", err)
	}
	if n := len(defaultFake.snapshot()); n != 0 {
		t.Fatalf("default init sent %d requests for an edited file", n)
	}

	sealFake := &stepFake{}
	sealed := newStepFakeClient(t, sealFake)
	sealed.PreparedFile = proof
	_, done, err := sealed.UploadStep(ctx, path, digest, size, meta, BlobUploadCursor{})
	if err != nil {
		t.Fatalf("sealed init: %v", err)
	}
	if done {
		t.Fatal("init reported done")
	}
	wire := sealFake.snapshot()
	if len(wire) != 1 || wire[0].method != http.MethodPost {
		t.Fatalf("sealed init sent %d requests, want one init", len(wire))
	}
}

func TestUploadStepSealRejectsChangedFileBeforeOnSend(t *testing.T) {
	data := []byte("0123456789")
	digest := blobDigest(data)
	size := int64(len(data))
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	ctx := context.Background()

	for _, tc := range []struct {
		name   string
		change func(t *testing.T, path string, data []byte, mtime time.Time)
	}{
		{"size grows", func(t *testing.T, path string, _ []byte, _ time.Time) {
			file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := file.Write([]byte("tail")); err != nil {
				t.Fatal(err)
			}
			_ = file.Close()
		}},
		{"mtime moves", func(t *testing.T, path string, _ []byte, mtime time.Time) {
			later := mtime.Add(time.Minute)
			if err := os.Chtimes(path, later, later); err != nil {
				t.Fatal(err)
			}
		}},
		{"identity replaced", func(t *testing.T, path string, data []byte, mtime time.Time) {
			replaceSameBytes(t, path, data, mtime)
		}},
		{"leaf becomes symlink", func(t *testing.T, path string, _ []byte, _ time.Time) {
			moved := path + ".moved"
			if err := os.Rename(path, moved); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(moved, path); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeBlobPayload(t, data)
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			proof, err := PrepareFrozenBlob(ctx, path, digest, size)
			if err != nil {
				t.Fatal(err)
			}
			tc.change(t, path, data, info.ModTime())

			f := &stepFake{}
			client := newStepFakeClient(t, f)
			client.PreparedFile = proof
			sends := 0
			client.OnSend = func(int64) error {
				sends++
				return nil
			}
			_, _, err = client.UploadStep(ctx, path, digest, size, meta, BlobUploadCursor{})
			if !errors.Is(err, ErrBlobProofInvalid) {
				t.Fatalf("error = %v, want ErrBlobProofInvalid", err)
			}
			if sends != 0 || len(f.snapshot()) != 0 {
				t.Fatal("a charge or request happened before the proof was refused")
			}
		})
	}
}

func TestUploadStepRejectsMismatchedOrForgedProofWithoutFallback(t *testing.T) {
	data := []byte("0123456789")
	otherData := []byte("abcdefghij")
	path := writeBlobPayload(t, data)
	otherPath := writeBlobPayload(t, otherData)
	digest := blobDigest(data)
	size := int64(len(data))
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	ctx := context.Background()
	proof, err := PrepareFrozenBlob(ctx, path, digest, size)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name   string
		path   string
		digest string
		size   int64
		proof  *FrozenBlobProof
	}{
		{"another path", otherPath, digest, size, proof},
		{"another digest", path, blobDigest(otherData), size, proof},
		{"another size", path, digest, size + 1, proof},
		{"zero proof", path, digest, size, &FrozenBlobProof{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &stepFake{}
			client := newStepFakeClient(t, f)
			client.PreparedFile = tc.proof
			sends := 0
			client.OnSend = func(int64) error {
				sends++
				return nil
			}
			_, _, err := client.UploadStep(ctx, tc.path, tc.digest, tc.size, meta, BlobUploadCursor{})
			if !errors.Is(err, ErrBlobProofInvalid) {
				t.Fatalf("error = %v, want ErrBlobProofInvalid", err)
			}
			if sends != 0 || len(f.snapshot()) != 0 {
				t.Fatal("a charge or request happened for a refused proof")
			}
		})
	}
}

func TestUploadStepSealedProofDoesNotBindBlobMetadata(t *testing.T) {
	data := stepPattern(23)
	path := writeBlobPayload(t, data)
	digest := blobDigest(data)
	size := int64(len(data))
	ctx := context.Background()
	proof, err := PrepareFrozenBlob(ctx, path, digest, size)
	if err != nil {
		t.Fatal(err)
	}
	f := &stepFake{}
	client := newStepFakeClient(t, f)
	client.PreparedFile = proof
	metaA := BlobMeta{Project: "/work/a", PartSize: 4}
	metaB := BlobMeta{Project: "/work/b", Kind: "other", PartSize: 4}

	// The proof is about the file only. The cursor carries the metadata binding.
	cur, _, err := client.UploadStep(ctx, path, digest, size, metaB, BlobUploadCursor{})
	if err != nil {
		t.Fatalf("proof refused for other metadata: %v", err)
	}
	if _, _, err := client.UploadStep(ctx, path, digest, size, metaA, cur); !errors.Is(err, ErrBlobCursorMismatch) {
		t.Fatalf("cursor bound to other metadata: %v", err)
	}
	stepUntilDone(t, client, path, data, metaB, cur)
}

func TestUploadStepSealedProofInitFailureKeepsCursorAndRetries(t *testing.T) {
	data := stepPattern(23)
	path := writeBlobPayload(t, data)
	digest := blobDigest(data)
	size := int64(len(data))
	meta := BlobMeta{Project: "/work/a", PartSize: 4}
	ctx := context.Background()
	proof, err := PrepareFrozenBlob(ctx, path, digest, size)
	if err != nil {
		t.Fatal(err)
	}
	f := &stepFake{}
	f.setInitReply(func([]byte) (int, string) {
		return http.StatusServiceUnavailable, `{"error":"busy"}`
	})
	client := newStepFakeClient(t, f)
	client.PreparedFile = proof

	cur, done, err := client.UploadStep(ctx, path, digest, size, meta, BlobUploadCursor{})
	if err == nil || done {
		t.Fatalf("failed init reported done=%v err=%v", done, err)
	}
	if cur.Phase != blobPhaseInit || cur.UploadID != "" {
		t.Fatalf("cursor advanced after failed init: %+v", cur)
	}
	f.setInitReply(nil)
	stepUntilDone(t, client, path, data, meta, cur)
}
