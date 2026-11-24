package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"

	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/agentstate"
	"agentrepo/internal/codecheckpoint"
	"agentrepo/internal/content"
	"agentrepo/internal/platform/safefs"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/contentfs"
)

// maxCheckpointMetadataBytes bounds every metadata object the verifier reads whole: the
// native state manifest and the code manifest. The size is checked before any buffer is
// allocated. It equals the codecheckpoint manifest ceiling, so no larger code manifest
// could be valid.
const maxCheckpointMetadataBytes = safefs.MaxMetadataBytes

// manifestFileName is the name the code manifest takes inside its private verify directory.
const manifestFileName = "manifest.json"

func protocolCheckpointVerifier(dataDir string) lineage.CheckpointVerifier {
	return protocolCheckpointVerifierWithEngine(dataDir, agentcatalog.Default().StateEngine())
}

// protocolCheckpointVerifierWithEngine is the production verifier over the
// engine this process actually built. A read-only Hub engine validates a v2
// attachment closure without any source root; a v1 engine rejects a v2 manifest
// explicitly instead of ignoring its fields.
func protocolCheckpointVerifierWithEngine(dataDir string, engine *agentstate.Engine) lineage.CheckpointVerifier {
	if engine == nil {
		engine = agentcatalog.Default().StateEngine()
	}
	return func(ctx context.Context, copy lineage.Copy, cp lineage.Checkpoint) error {
		// A "verified" label is never proof, and this verifier holds no trusted native resume
		// evidence. READY/verified comes only from an accepted signed attestation, which the
		// recovery service verifies. A stored verified label is refused here, before any byte
		// is read. A legacy verified package reaches restore through the recovery view, which
		// demotes the label to partial before it calls this verifier.
		if cp.Recoverability == "verified" {
			return lineage.ErrUnsupported
		}
		return verifyCheckpointEvidence(ctx, dataDir, engine, copy, cp)
	}
}

// verifyCheckpointEvidence checks the stored bytes of a checkpoint package: the code evidence,
// the native manifest, the digest of every closure object, and the main transcript's NativeCut
// and CoversThrough. It does not read Recoverability to grant anything. Authorizing a verified
// label is a separate decision, made by the caller and the recovery service.
func verifyCheckpointEvidence(ctx context.Context, dataDir string, engine *agentstate.Engine, copy lineage.Copy, cp lineage.Checkpoint) error {
	if cp.Code != nil {
		if err := verifyCodeBindingContext(ctx, dataDir, cp); err != nil {
			return err
		}
	}
	// "live" is accepted because Export re-reads the entire closure after
	// upload and refuses a mixed snapshot. The mode records that no process
	// stop was proven; the package itself is still byte-consistent.
	if cp.CaptureMode != "live" && cp.CaptureMode != "quiesced" {
		return lineage.ErrUnsupported
	}
	raw, err := casReadBounded(ctx, dataDir, cp.Manifest, maxCheckpointMetadataBytes)
	if err != nil {
		return err
	}
	manifest, err := engine.ReadManifest(raw)
	if err != nil {
		return err
	}
	if manifest.SessionKey != copy.NativeKey || !reflect.DeepEqual(manifest.Workspace, cp.Workspace) {
		return lineage.ErrConflict
	}
	adapter, ok := engine.For(manifest.Agent)
	if !ok {
		return lineage.ErrUnsupported
	}
	if manifest.Workspace != nil {
		if err := verifyWorkspaceSupplements(ctx, dataDir, manifest.Workspace.Supplements); err != nil {
			return err
		}
	}
	transcript := transcriptFor(manifest.Agent)
	expected := map[string]bool{}
	for _, digest := range cp.Objects {
		expected[digest] = true
	}
	closure := map[string]bool{}
	for _, file := range manifest.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		closure[file.SHA256] = true
		if !expected[file.SHA256] {
			return lineage.ErrConflict
		}
		obj, err := openCAS(dataDir, file.SHA256)
		if err != nil {
			return err
		}
		if file.Kind == agentstate.KindOpaque {
			err = verifyOpaqueObject(ctx, obj, transcript, cp)
		} else {
			err = verifyNativeObject(ctx, obj, file.Kind == adapter.MainKind(), transcript, cp)
		}
		obj.close()
		if err != nil {
			return err
		}
	}
	if len(expected) != len(closure) {
		return lineage.ErrConflict
	}
	return nil
}

// verifyWorkspaceSupplements proves every declared Hub-stored worktree asset is
// present, has the recorded size and hashes to the recorded digest. The
// declaration crossed a machine boundary, so it is untrusted input: a path must
// be a portable, non-excluded worktree path, and a duplicate or oversized object
// is refused before any byte is streamed.
func verifyWorkspaceSupplements(ctx context.Context, dataDir string, items []sessions.WorkspaceSupplement) error {
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !lineage.ValidHash(item.SHA256) || item.Size <= 0 || item.Size > content.MaxObjectSize {
			return lineage.ErrConflict
		}
		reason, err := codecheckpoint.ExcludedReason(item.Path)
		if err != nil || reason != "" {
			return lineage.ErrConflict
		}
		if seen[item.Path] {
			return lineage.ErrConflict
		}
		seen[item.Path] = true
		obj, err := openCAS(dataDir, item.SHA256)
		if err != nil {
			return err
		}
		if obj.size != item.Size {
			obj.close()
			return lineage.ErrConflict
		}
		err = obj.stream(ctx, func(io.Reader) error { return nil })
		obj.close()
		if err != nil {
			return err
		}
	}
	return nil
}

// verifyOpaqueObject renders an opaque package into the adapter's record stream and
// checks the resulting cut and head. The package is one structured document, so
// parsing it as JSONL would report an incomplete stream instead of a genuine
// mismatch.
func verifyOpaqueObject(ctx context.Context, obj *casObject, transcript sessions.TranscriptAdapter, cp lineage.Checkpoint) error {
	renderer, ok := transcript.(sessions.PackageTranscriptRenderer)
	if !ok {
		return lineage.ErrUnsupported
	}
	var payload bytes.Buffer
	if err := obj.stream(ctx, func(r io.Reader) error {
		_, copyErr := io.Copy(&payload, io.LimitReader(r, content.MaxObjectSize+1))
		return copyErr
	}); err != nil {
		return err
	}
	if int64(payload.Len()) > content.MaxObjectSize {
		return lineage.ErrConflict
	}
	lines, err := renderer.RenderPackage(payload.Bytes())
	if err != nil {
		return err
	}
	var rendered bytes.Buffer
	for _, line := range lines {
		rendered.Write(line)
		rendered.WriteByte(10)
	}
	stats, err := lineage.ReadTranscriptStats(ctx, &rendered, transcript)
	if err != nil {
		return err
	}
	if !stats.Complete || stats.Cut != cp.NativeCut || stats.Head != cp.CoversThrough {
		return lineage.ErrCheckpointLag
	}
	return nil
}

// verifyNativeObject streams one closure object and checks its bytes against their digest.
// For the main transcript, the parser reads the same stream, so the cut and head it reports
// describe exactly the bytes the digest covers. The parse must end on a record boundary, and
// it must match the checkpoint's native cut and covered history head.
func verifyNativeObject(ctx context.Context, obj *casObject, main bool, transcript sessions.TranscriptAdapter, cp lineage.Checkpoint) error {
	if !main || transcript == nil {
		return obj.stream(ctx, func(io.Reader) error { return nil })
	}
	var stats lineage.TranscriptStats
	if err := obj.stream(ctx, func(r io.Reader) error {
		var err error
		stats, err = lineage.ReadTranscriptStats(ctx, r, transcript)
		return err
	}); err != nil {
		return err
	}
	if !stats.Complete || stats.Cut != cp.NativeCut || stats.Head != cp.CoversThrough {
		return lineage.ErrCheckpointLag
	}
	return nil
}

// transcriptFor returns the transcript parser registered for agent, or nil when none is.
func transcriptFor(agent string) sessions.TranscriptAdapter {
	for _, t := range agentcatalog.Default().Transcripts() {
		if t.Name() == agent {
			return t
		}
	}
	return nil
}

// testVerifierFactory is the single hook a protocol-flow test may set to replace the
// checkpoint verifier. Production never sets it, so the Hub always gets the production
// verifier. A test that sets it must label its verifier as
// synthetic, and must restore the previous value when it finishes.
var testVerifierFactory func(dataDir string) lineage.CheckpointVerifier

// hubCheckpointVerifier returns the verifier the Hub uses with the v1 engine.
// It is kept for protocol-flow tests and for the text-only recovery callback.
func hubCheckpointVerifier(dataDir string) lineage.CheckpointVerifier {
	return hubCheckpointVerifierWithEngine(dataDir, agentcatalog.Default().StateEngine())
}

// hubCheckpointVerifierWithEngine returns the verifier for the Hub's configured
// engine. It is the production verifier unless a test has installed a synthetic
// one.
func hubCheckpointVerifierWithEngine(dataDir string, engine *agentstate.Engine) lineage.CheckpointVerifier {
	if testVerifierFactory != nil {
		return testVerifierFactory(dataDir)
	}
	return protocolCheckpointVerifierWithEngine(dataDir, engine)
}

// casObject is one CAS object opened for reading. Only a regular file is accepted: a
// symlink, a junction, a directory or another non-regular entry is refused before any byte
// is read. size is the length of the file when it was opened.
type casObject struct {
	digest string
	f      *os.File
	size   int64
}

// openCAS opens the CAS object named by digest. The digest must be lowercase SHA-256 hex,
// so the path is always objects/<2 hex>/<64 hex> under the objects directory and cannot
// leave it. The caller must close the object.
func openCAS(dataDir, digest string) (*casObject, error) {
	if !lineage.ValidHash(digest) {
		return nil, lineage.ErrConflict
	}
	path := filepath.Join(contentfs.ObjectsDir(dataDir), digest[:2], digest)
	link, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !link.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: checkpoint object %s is not a regular file", lineage.ErrConflict, digest)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !fi.Mode().IsRegular() || !os.SameFile(link, fi) {
		_ = f.Close()
		return nil, fmt.Errorf("%w: checkpoint object %s changed while it was opened", lineage.ErrConflict, digest)
	}
	return &casObject{digest: digest, f: f, size: fi.Size()}, nil
}

func (o *casObject) close() {
	_ = o.f.Close()
}

// stream passes the object's bytes to fn in one ordered read. The reader fn receives hashes
// exactly the bytes fn consumes, so a parser that runs on that reader sees the bytes the
// digest covers. After fn returns, the rest of the object is drained through the same hash.
// The read stops at the size recorded when the object was opened plus one byte, so a file
// that grows cannot read past the size that was checked. The stream fails when its length
// differs from that size or when its SHA-256 differs from the digest. fn must not trust
// its results until stream returns nil.
func (o *casObject) stream(ctx context.Context, fn func(io.Reader) error) error {
	h := sha256.New()
	src := &countingReader{r: io.TeeReader(io.LimitReader(ctxReader{ctx: ctx, r: o.f}, o.size+1), h)}
	if err := fn(src); err != nil {
		return err
	}
	if _, err := io.Copy(io.Discard, src); err != nil {
		return err
	}
	if src.n != o.size {
		return fmt.Errorf("%w: checkpoint object %s changed size while it was read", lineage.ErrConflict, o.digest)
	}
	if hex.EncodeToString(h.Sum(nil)) != o.digest {
		return fmt.Errorf("checkpoint object checksum mismatch")
	}
	return nil
}

// ctxReader fails a read as soon as ctx is done, so a long copy stops between chunks.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// countingReader counts the bytes that pass through it.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// casReadBounded reads a metadata object whole. It refuses an object larger than limit
// before it allocates anything, and then checks the bytes against the digest.
func casReadBounded(ctx context.Context, dataDir, digest string, limit int64) ([]byte, error) {
	obj, err := openCAS(dataDir, digest)
	if err != nil {
		return nil, err
	}
	defer obj.close()
	if obj.size > limit {
		return nil, fmt.Errorf("%w: checkpoint object %s is %d bytes, limit is %d", lineage.ErrConflict, digest, obj.size, limit)
	}
	var buf bytes.Buffer
	buf.Grow(int(obj.size))
	if err := obj.stream(ctx, func(r io.Reader) error {
		_, err := io.Copy(&buf, r)
		return err
	}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// casRead is the bounded compatibility form of casReadBounded for metadata objects.
func casRead(dataDir, digest string) ([]byte, error) {
	return casReadBounded(context.Background(), dataDir, digest, maxCheckpointMetadataBytes)
}

// verifyCodeBinding is verifyCodeBindingContext without a caller context.
func verifyCodeBinding(dataDir string, cp lineage.Checkpoint) error {
	return verifyCodeBindingContext(context.Background(), dataDir, cp)
}

// verifyCodeBindingContext checks a checkpoint's code evidence with the real codecheckpoint.Verify.
// The binding must name this checkpoint and agree with its code manifest. The manifest is read
// from CAS within maxCheckpointMetadataBytes and checked by its digest. The bundle is streamed
// from CAS into a private temporary directory, hashed on the way, and then Verify confirms that
// the manifest matches its file, that the bundle matches its digest, and that the bundle holds
// the snapshot the manifest describes. Digest equality alone is not accepted: a byte string that
// is not a Git bundle fails here. This check proves the code evidence only. It does not prove a
// native resume.
func verifyCodeBindingContext(ctx context.Context, dataDir string, cp lineage.Checkpoint) error {
	c := cp.Code
	if c == nil {
		return lineage.ErrUnsupported
	}
	if c.CheckpointID != cp.ID || c.SnapshotSHA == "" || c.TreeSHA == "" || c.AdapterVersion == "" || c.ExcludeRules == "" {
		return lineage.ErrConflict
	}
	rawManifest, err := casReadBounded(ctx, dataDir, c.ManifestSHA256, maxCheckpointMetadataBytes)
	if err != nil {
		return err
	}
	var m codecheckpoint.Manifest
	if err := json.Unmarshal(rawManifest, &m); err != nil {
		return lineage.ErrConflict
	}
	if (m.CheckpointID != "" && m.CheckpointID != cp.ID) ||
		m.SnapshotSHA != c.SnapshotSHA || m.TreeSHA != c.TreeSHA ||
		m.BundleSHA256 != c.BundleSHA256 || m.SourceHEAD != c.SourceHEAD || m.ExcludeRules != c.ExcludeRules {
		return lineage.ErrConflict
	}
	if !safeBundleFile(m.BundleFile) {
		return lineage.ErrConflict
	}
	bundle, err := openCAS(dataDir, c.BundleSHA256)
	if err != nil {
		return err
	}
	defer bundle.close()
	if bundle.size > content.MaxObjectSize {
		return fmt.Errorf("%w: code bundle is %d bytes, limit is %d", lineage.ErrConflict, bundle.size, content.MaxObjectSize)
	}
	dir, err := os.MkdirTemp("", "ccverify-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	manifestPath := filepath.Join(dir, manifestFileName)
	bundlePath := filepath.Join(dir, m.BundleFile)
	if err := os.WriteFile(manifestPath, rawManifest, 0o600); err != nil {
		return err
	}
	if err := stageBundle(ctx, bundle, dir, m.BundleFile); err != nil {
		return err
	}
	if err := codecheckpoint.Verify(ctx, codecheckpoint.Package{
		Manifest: m, BundlePath: bundlePath, ManifestPath: manifestPath,
	}); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return fmt.Errorf("%w: 代码证据校验失败：%v", lineage.ErrConflict, err)
	}
	return nil
}

// safeBundleFile accepts one plain file name for the bundle inside the private directory. The
// name must not escape that directory, and it must not replace the manifest file.
func safeBundleFile(name string) bool {
	return name != "" && name != manifestFileName && filepath.Base(name) == name && filepath.IsLocal(name)
}

// stageBundle copies the bundle object into dir under a private temporary name, hashes it on the
// way, fsyncs it, and renames it to name. Bytes that do not match the digest fail before the
// final name exists. The caller removes dir on every path.
func stageBundle(ctx context.Context, obj *casObject, dir, name string) error {
	tmp, err := os.CreateTemp(dir, ".bundle-*.partial")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	err = obj.stream(ctx, func(r io.Reader) error {
		_, err := io.Copy(tmp, r)
		return err
	})
	if err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmpPath, filepath.Join(dir, name))
	}
	if err != nil {
		_ = os.Remove(tmpPath)
	}
	return err
}
