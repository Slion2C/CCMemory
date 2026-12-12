package codecheckpoint

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

// Manifest binds a bundle to the exact source it came from and to every file it contains.
type Manifest struct {
	Schema string `json:"schema"`
	Mode   string `json:"mode"`
	// Kind is KindGit (or empty for legacy manifests) or KindDirectory. Directory
	// snapshots capture a plain tree and restore into an empty plain directory.
	Kind         string `json:"kind,omitempty"`
	CheckpointID string `json:"checkpoint_id,omitempty"`
	SessionKey   string `json:"session_key,omitempty"`
	RefName      string `json:"ref_name"`
	// SourceHEAD identifies the source commit. It is recorded for provenance only. The
	// snapshot does not contain its history. Empty when HEAD was unborn.
	SourceHEAD string `json:"source_head"`
	// SnapshotSHA is the parentless snapshot commit that the bundle holds under RefName.
	SnapshotSHA  string `json:"snapshot_sha"`
	TreeSHA      string `json:"tree_sha"`
	BundleFile   string `json:"bundle_file"`
	BundleSHA256 string `json:"bundle_sha256"`
	// Files lists every file in the snapshot, sorted by path.
	Files []FileEntry `json:"files"`
	// Deleted lists tracked paths that are absent from the working tree. They are not in
	// the snapshot.
	Deleted []string `json:"deleted"`
	// Excluded lists every path that was left out and why. Ignored paths are collapsed
	// to their top-level directory.
	Excluded []Exclusion   `json:"excluded"`
	Exclude  ExcludePolicy `json:"exclude"`
	// ExcludeRules names the built-in rule set that was applied.
	ExcludeRules string `json:"exclude_rules"`
	// GlobalExcludesSHA256 is the SHA-256 of the user's global excludes file that the capture
	// read. It is empty when no such file was read. The path itself is not recorded.
	GlobalExcludesSHA256 string `json:"global_excludes_sha256,omitempty"`
	// Limits are the limits that the capture enforced. Restore and Verify check every file
	// against them.
	Limits    Limits `json:"limits"`
	CreatedAt string `json:"created_at,omitempty"`
}

// FileEntry records one file in the snapshot.
type FileEntry struct {
	Path    string `json:"path"`
	Mode    string `json:"mode"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
	GitBlob string `json:"git_blob"`
}

// Exclusion records one excluded path and its reason.
type Exclusion struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

var (
	hex40Pattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	hex64Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// checkLimitsCeiling checks limits declared by a manifest. They must be positive, and they
// must not exceed the absolute ceilings.
func checkLimitsCeiling(l Limits) error {
	if l.MaxFileBytes <= 0 || l.MaxTotalBytes <= 0 || l.MaxFiles <= 0 {
		return fmt.Errorf("%w: manifest limits must be positive", ErrVerify)
	}
	if l.MaxFileBytes > MaxAllowedFileBytes || l.MaxTotalBytes > MaxAllowedTotalBytes || l.MaxFiles > MaxAllowedFiles {
		return fmt.Errorf("%w: manifest limits exceed the absolute ceilings", ErrTooLarge)
	}
	return nil
}

// validateManifest checks the structure of a manifest, the declared limits, every file
// record against those limits, and the safety of every path. It runs before any target
// write in Restore, and before any publish in Capture. It does not read the bundle.
func validateManifest(m Manifest) error {
	if m.Schema != SchemaV1 {
		return fmt.Errorf("%w: unsupported schema %q", ErrVerify, m.Schema)
	}
	if m.Mode != ModeCodeContent {
		return fmt.Errorf("%w: unsupported mode %q", ErrUnsupported, m.Mode)
	}
	switch m.Kind {
	case "", KindGit, KindDirectory:
	default:
		return fmt.Errorf("%w: unsupported kind %q", ErrUnsupported, m.Kind)
	}
	if m.Kind == KindDirectory {
		if m.SourceHEAD != "" || len(m.Deleted) != 0 || m.GlobalExcludesSHA256 != "" {
			return fmt.Errorf("%w: directory manifest carries git-only fields", ErrVerify)
		}
	}
	if m.CheckpointID != "" {
		if err := validateIdentifier("checkpoint id", m.CheckpointID); err != nil {
			return err
		}
	}
	if m.SessionKey != "" {
		if err := validateIdentifier("session key", m.SessionKey); err != nil {
			return err
		}
	}
	if m.SourceHEAD != "" && !hex40Pattern.MatchString(m.SourceHEAD) {
		return fmt.Errorf("%w: source head is not a sha1", ErrVerify)
	}
	if !hex40Pattern.MatchString(m.SnapshotSHA) || !hex40Pattern.MatchString(m.TreeSHA) {
		return fmt.Errorf("%w: snapshot or tree id is not a sha1", ErrVerify)
	}
	refOK := m.RefName == snapshotRefName(m.SnapshotSHA)
	if !refOK && m.CheckpointID != "" {
		// Legacy manifests are checkpoint-scoped. New manifests are
		// snapshot-scoped and have no checkpoint ID.
		refOK = m.RefName == refNameFor(m.SessionKey, m.CheckpointID)
	}
	if !refOK {
		return fmt.Errorf("%w: ref %q does not match snapshot %s", ErrVerify, m.RefName, m.SnapshotSHA)
	}
	if !isBundleFileName(m.BundleFile, m.CheckpointID, m.SnapshotSHA) {
		return fmt.Errorf("%w: bundle file %q", ErrUnsafePath, m.BundleFile)
	}
	if !hex64Pattern.MatchString(m.BundleSHA256) {
		return fmt.Errorf("%w: bundle sha256 is malformed", ErrVerify)
	}
	if m.GlobalExcludesSHA256 != "" && !hex64Pattern.MatchString(m.GlobalExcludesSHA256) {
		return fmt.Errorf("%w: global excludes sha256 is malformed", ErrVerify)
	}
	if err := validateExtraPatterns(m.Exclude.Extra); err != nil {
		return err
	}
	if err := checkLimitsCeiling(m.Limits); err != nil {
		return err
	}
	if len(m.Files) > m.Limits.MaxFiles {
		return fmt.Errorf("%w: %d files, manifest limit %d", ErrTooLarge, len(m.Files), m.Limits.MaxFiles)
	}

	var total int64
	prev := ""
	paths := make([]string, 0, len(m.Files))
	for i, f := range m.Files {
		if err := validateRelPath(f.Path); err != nil {
			return err
		}
		if i > 0 && f.Path <= prev {
			return fmt.Errorf("%w: files are not strictly sorted at %q", ErrVerify, f.Path)
		}
		prev = f.Path
		paths = append(paths, f.Path)
		if f.Mode != "100644" && f.Mode != "100755" {
			return fmt.Errorf("%w: file %q has mode %q", ErrUnsupported, f.Path, f.Mode)
		}
		if f.Size < 0 || !hex64Pattern.MatchString(f.SHA256) || !hex40Pattern.MatchString(f.GitBlob) {
			return fmt.Errorf("%w: file %q has a malformed record", ErrVerify, f.Path)
		}
		if f.Size > m.Limits.MaxFileBytes {
			return fmt.Errorf("%w: file %q is %d bytes, manifest limit %d", ErrTooLarge, f.Path, f.Size, m.Limits.MaxFileBytes)
		}
		total += f.Size
		if total > m.Limits.MaxTotalBytes {
			return fmt.Errorf("%w: total content exceeds the manifest limit %d", ErrTooLarge, m.Limits.MaxTotalBytes)
		}
		if reason := exclusionReason(f.Path, m.Exclude.Extra); reason != "" {
			return fmt.Errorf("%w: file %q is excluded by policy (%s)", ErrVerify, f.Path, reason)
		}
	}
	if err := validateFileSet(paths); err != nil {
		return err
	}
	fileSet := make(map[string]bool, len(paths))
	for _, p := range paths {
		fileSet[p] = true
	}
	for _, d := range m.Deleted {
		if err := validateRelPath(d); err != nil {
			return err
		}
		if fileSet[d] {
			return fmt.Errorf("%w: %q is listed as both deleted and in the snapshot", ErrVerify, d)
		}
	}
	for _, e := range m.Excluded {
		if err := validateRelPath(strings.TrimSuffix(e.Path, "/")); err != nil {
			return err
		}
	}
	return nil
}

// isBundleFileName requires a bare file name, so a manifest cannot point outside its
// directory. New manifests use the snapshot address; legacy manifests use the
// checkpoint ID.
func isBundleFileName(name, checkpointID, snapshotSHA string) bool {
	if strings.ContainsAny(name, `/\`) {
		return false
	}
	if checkpointID != "" && name == checkpointID+bundleSuffix {
		return true
	}
	return name == snapshotBundleName(snapshotSHA)
}

// LoadManifest reads and validates a manifest file. The read stops at 16 MiB, unknown fields
// are rejected, and so is any data after the single JSON object.
func LoadManifest(manifestPath string) (Manifest, error) {
	f, err := os.Open(manifestPath)
	if err != nil {
		return Manifest{}, fmt.Errorf("read manifest: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxManifestBytes+1))
	if err != nil {
		return Manifest{}, fmt.Errorf("read manifest: %w", err)
	}
	if len(data) > maxManifestBytes {
		return Manifest{}, fmt.Errorf("%w: manifest exceeds %d bytes", ErrTooLarge, maxManifestBytes)
	}
	return decodeManifest(data)
}

func decodeManifest(data []byte) (Manifest, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var m Manifest
	if err := dec.Decode(&m); err != nil {
		return Manifest{}, fmt.Errorf("%w: decode manifest: %v", ErrVerify, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return Manifest{}, fmt.Errorf("%w: data after the manifest object", ErrVerify)
	}
	if err := validateManifest(m); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

// canonicalJSON gives one byte form per manifest, so equality can be checked by bytes.
func canonicalJSON(m Manifest) ([]byte, error) {
	return json.Marshal(m)
}
