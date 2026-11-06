package livesync

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/sessions/lineage"
)

const (
	DeltaTaskVersion                = 1
	MaxTaskDependencies             = 256
	MaxPreparedRawBytes       int64 = 64 << 20
	MaxPreparedSanitizedBytes int64 = 128 << 20
)

var ErrDeltaDependency = errors.New("delta_dependency_invalid")

// DependencyObject is local sender metadata, never a Hub capability. Uploaded
// means PutFile returned this exact digest; only a final live receipt permits
// CommitDelta to merge its manifest reference into the acknowledged closure.
type DependencyObject struct {
	Logical  string `json:"logical"`
	SHA256   string `json:"sha256"`
	Size     int64  `json:"size"`
	Path     string `json:"path"`
	Uploaded bool   `json:"uploaded"`
}

func dependencyObjectPath(dir, digest string) (string, error) {
	if !lineage.ValidHash(digest) {
		return "", ErrDeltaDependency
	}
	root, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, "dependency-objects", digest+".staged"), nil
}

// StageDeltaDependency stores sanitized bytes by their own content address.
// Existing content is verified, never overwritten to repair an older task. The
// shared object is retained after CommitDelta: another pending task may use it.
func StageDeltaDependency(ctx context.Context, dir string, ref DependencyRef, data []byte) (DependencyObject, error) {
	if err := ctx.Err(); err != nil {
		return DependencyObject{}, err
	}
	if ref.Logical == "" || !lineage.ValidHash(ref.RawSHA256) || int64(len(data)) != ref.Size || ref.Size < 0 || ref.Size > MaxPreparedSanitizedBytes || sha256Hex(data) != ref.SHA256 {
		return DependencyObject{}, ErrDeltaDependency
	}
	path, err := dependencyObjectPath(dir, ref.SHA256)
	if err != nil {
		return DependencyObject{}, err
	}
	object := DependencyObject{Logical: ref.Logical, SHA256: ref.SHA256, Size: ref.Size, Path: path}
	info, err := os.Lstat(path)
	if err == nil {
		if !info.Mode().IsRegular() {
			return object, ErrDeltaDependency
		}
		return object, verifyDependencyObject(ctx, object)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return object, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return object, err
	}
	if info, err := os.Lstat(filepath.Dir(path)); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return object, ErrDeltaDependency
	}
	if err := atomicfile.Write(path, data); err != nil {
		return object, err
	}
	return object, nil
}

func verifyDependencyObject(ctx context.Context, object DependencyObject) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := os.Lstat(object.Path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != object.Size {
		return ErrDeltaDependency
	}
	f, err := os.Open(object.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 64<<10)
	var count int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, readErr := f.Read(buf)
		count += int64(n)
		if count > object.Size {
			return ErrDeltaDependency
		}
		_, _ = h.Write(buf[:n])
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return readErr
		}
	}
	if count != object.Size || hex.EncodeToString(h.Sum(nil)) != object.SHA256 {
		return ErrObjectDigest
	}
	return nil
}

// validateDeltaTask leaves version-zero payloads under their original contract.
// New tasks bind every frozen dependency to the immutable manifest and publish.
func validateDeltaTask(t DeltaTask, dir string) error {
	if t.LocalVersion == 0 {
		if len(t.DependencyObjects) != 0 {
			return ErrDeltaDependency
		}
		return nil
	}
	if t.LocalVersion != DeltaTaskVersion {
		return fmt.Errorf("%w: unsupported local version", ErrDeltaDependency)
	}
	m := t.Manifest
	if m.Schema != DeltaSchema || m.Mode != DeltaMode || m.Canonical || m.Recoverable != DeltaRecoverable || t.ID != m.BatchID || t.SourceKey != m.LineageID {
		return ErrDeltaDependency
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if sha256Hex(raw) != t.ManifestSHA256 || t.Publish == nil || t.Publish.Live == nil {
		return ErrDeltaDependency
	}
	q := t.Publish
	p := q.Live
	if q.Version != lineage.Version || q.RequestID == "" || q.Action != "live.publish" || q.LineageID != m.LineageID || q.Copy.ID != m.CopyID || q.Claim.CopyID != m.CopyID || q.Runtime != q.Claim.Runtime || m.Fence.LeaseID != q.Claim.LeaseID || m.Fence.ClaimEpoch != q.Claim.Epoch || m.Fence.RuntimeGeneration != q.Runtime.Generation || m.Fence.HeadRecords != q.ExpectedHead.Records || m.Fence.HeadHash != q.ExpectedHead.Hash || p.Kind != lineage.KindDelta || p.BatchID != m.BatchID || p.Object.SHA256 != t.ManifestSHA256 || p.Object.Size != int64(len(raw)) || !bytes.Equal(p.Manifest, raw) {
		return ErrDeltaDependency
	}
	if len(t.DependencyObjects) != len(m.DependencyUpdates) || len(t.DependencyObjects) > MaxTaskDependencies || m.ScopeSize < 0 || m.ScopeSize > MaxPreparedSanitizedBytes {
		return ErrDeltaDependency
	}
	total := m.ScopeSize
	seen := map[string]bool{}
	for i, object := range t.DependencyObjects {
		ref := m.DependencyUpdates[i]
		if object.Logical == "" || seen[object.Logical] || object.Logical != ref.Logical || object.SHA256 != ref.SHA256 || object.Size != ref.Size || !lineage.ValidHash(ref.RawSHA256) || object.Size < 0 || object.Size > MaxPreparedSanitizedBytes-total {
			return ErrDeltaDependency
		}
		seen[object.Logical] = true
		total += object.Size
		want, err := dependencyObjectPath(dir, object.SHA256)
		if err != nil {
			return err
		}
		actual, err := filepath.Abs(object.Path)
		if err != nil || filepath.Clean(actual) != want {
			return ErrDeltaDependency
		}
		if t.State != StatePlanned && !object.Uploaded {
			return ErrDeltaDependency
		}
	}
	switch t.State {
	case StatePlanned, StateScopeUploaded, StateManifestUploaded, StatePublished:
		return nil
	default:
		return ErrDeltaDependency
	}
}
