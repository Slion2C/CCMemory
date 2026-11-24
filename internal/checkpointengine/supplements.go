package checkpointengine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"agentrepo/internal/codecheckpoint"
	"agentrepo/internal/content"
	"agentrepo/internal/platform/pathidentity"
	"agentrepo/internal/sessions"
)

// A workspace supplement is one worktree asset that must not travel through the
// code remote: a dataset, a model, or any file a Git host would refuse. The
// declaration lives in the repository, the bytes live in the Hub content store,
// and the checkpoint records the digest. Nothing is read unless the operator
// opted in, and a declared path that names a credential is refused rather than
// uploaded.

const (
	// SupplementManifestName is the declaration path below the worktree root.
	SupplementManifestName = ".agentrepo/supplements.json"
	// supplementManifestBytes bounds the declaration file, not the assets.
	supplementManifestBytes = 64 << 10
)

// supplementManifest is the on-disk declaration. It is versioned so a future
// shape cannot be misread as this one.
type supplementManifest struct {
	Version int      `json:"version"`
	Include []string `json:"include"`
}

// supplementPlan is one validated declared asset before it is read.
type supplementPlan struct {
	// Rel is the slash-separated path below the worktree root.
	Rel string
	// Abs is the canonical absolute source path.
	Abs string
	// Mode carries the executable bit only.
	Mode uint32
}

// planSupplements reads and validates the declaration. It returns nil when the
// feature is off or the declaration is absent, which keeps every existing
// repository byte-for-byte unaffected.
func (e *Engine) planSupplements(ctx context.Context, w WorkspaceInfo) ([]supplementPlan, error) {
	policy := e.opts.WorkspacePolicy.normalized()
	if !policy.SupplementsEnabled || w.WorktreeRoot == "" {
		return nil, nil
	}
	declaration := filepath.Join(w.WorktreeRoot, filepath.FromSlash(SupplementManifestName))
	info, err := os.Lstat(declaration)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("工作区补充包声明必须是普通文件：%s", SupplementManifestName)
	}
	if info.Size() > supplementManifestBytes {
		return nil, fmt.Errorf("工作区补充包声明超过 %d 字节上限：%s", supplementManifestBytes, SupplementManifestName)
	}
	raw, err := os.ReadFile(declaration)
	if err != nil {
		return nil, err
	}
	var manifest supplementManifest
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&manifest); err != nil {
		return nil, fmt.Errorf("工作区补充包声明无法解析（%s）：%v", SupplementManifestName, err)
	}
	if manifest.Version != 1 {
		return nil, fmt.Errorf("工作区补充包声明版本不受支持：%d", manifest.Version)
	}
	if len(manifest.Include) == 0 {
		return nil, fmt.Errorf("工作区补充包声明没有任何 include 条目：%s", SupplementManifestName)
	}
	if len(manifest.Include) > policy.SupplementMaxFiles {
		return nil, fmt.Errorf("工作区补充包条目数 %d 超过上限 %d", len(manifest.Include), policy.SupplementMaxFiles)
	}
	root, err := filepath.EvalSymlinks(w.WorktreeRoot)
	if err != nil {
		return nil, err
	}
	plans := make([]supplementPlan, 0, len(manifest.Include))
	seen := make(map[string]bool, len(manifest.Include))
	for _, declared := range manifest.Include {
		plan, err := validateSupplement(ctx, root, declared)
		if err != nil {
			return nil, err
		}
		if seen[plan.Rel] {
			return nil, fmt.Errorf("工作区补充包条目重复：%s", plan.Rel)
		}
		seen[plan.Rel] = true
		plans = append(plans, plan)
	}
	sort.Slice(plans, func(i, j int) bool { return plans[i].Rel < plans[j].Rel })
	return plans, nil
}

// validateSupplement resolves one declared path and applies every refusal. It
// never reads the asset's bytes: a refused path must not be opened at all.
func validateSupplement(ctx context.Context, root, declared string) (supplementPlan, error) {
	rel := path.Clean(strings.ReplaceAll(strings.TrimSpace(declared), `\`, "/"))
	if rel == "" || rel == "." || strings.HasPrefix(rel, "/") || len(rel) > 4096 {
		return supplementPlan{}, fmt.Errorf("工作区补充包路径无效：%q", declared)
	}
	if !filepath.IsLocal(filepath.FromSlash(rel)) {
		return supplementPlan{}, fmt.Errorf("工作区补充包路径越界：%q", declared)
	}
	// The same built-in rules the Git side uses: no VCS metadata, no cache
	// directory, no environment file and no credential.
	reason, err := codecheckpoint.ExcludedReason(rel)
	if err != nil {
		return supplementPlan{}, fmt.Errorf("工作区补充包路径无效：%q", declared)
	}
	if reason != "" {
		return supplementPlan{}, fmt.Errorf("工作区补充包不能包含受保护路径（%s）：%s", reason, rel)
	}
	abs := filepath.Join(root, filepath.FromSlash(rel))
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return supplementPlan{}, fmt.Errorf("工作区补充包文件不存在或不可读取：%s", rel)
	}
	if !withinRoot(root, resolved) {
		return supplementPlan{}, fmt.Errorf("工作区补充包路径越界：%s", rel)
	}
	if !pathidentity.SameExisting(abs, resolved) {
		return supplementPlan{}, fmt.Errorf("工作区补充包路径包含符号链接：%s", rel)
	}
	info, err := os.Lstat(resolved)
	if err != nil {
		return supplementPlan{}, fmt.Errorf("工作区补充包无法读取：%s", rel)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return supplementPlan{}, fmt.Errorf("工作区补充包必须是普通文件：%s", rel)
	}
	mode := uint32(0o644)
	if info.Mode().Perm()&0o100 != 0 {
		mode = 0o755
	}
	return supplementPlan{Rel: rel, Abs: resolved, Mode: mode}, nil
}

// withinRoot reports whether child is root itself or below it.
func withinRoot(root, child string) bool {
	rel, err := filepath.Rel(root, child)
	if err != nil {
		return false
	}
	return rel == "." || filepath.IsLocal(rel)
}

// frozenSupplement is one asset copied into the private CAS directory together
// with the identity facts a later recheck compares.
type frozenSupplement struct {
	plan    supplementPlan
	sha256  string
	size    int64
	modTime int64
}

// freezeSupplements copies every planned asset into the checkpoint CAS
// directory, hashing it in the same pass. It enforces the per-file and total
// ceilings before a byte is copied, so an oversized declaration fails fast.
func (e *Engine) freezeSupplements(ctx context.Context, plans []supplementPlan) ([]frozenSupplement, error) {
	if len(plans) == 0 {
		return nil, nil
	}
	policy := e.opts.WorkspacePolicy.normalized()
	dir := filepath.Join(e.opts.DataDir, "runner", "checkpoint-objects")
	frozen := make([]frozenSupplement, 0, len(plans))
	var total int64
	for _, plan := range plans {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		info, err := os.Lstat(plan.Abs)
		if err != nil {
			return nil, fmt.Errorf("工作区补充包无法读取：%s", plan.Rel)
		}
		if info.Size() > policy.SupplementMaxFileBytes {
			return nil, fmt.Errorf("工作区补充包单文件超过上限（%d MiB）：%s", policy.SupplementMaxFileBytes>>20, plan.Rel)
		}
		total += info.Size()
		if total > policy.SupplementMaxTotalBytes {
			return nil, fmt.Errorf("工作区补充包总量超过上限（%d MiB）", policy.SupplementMaxTotalBytes>>20)
		}
		digest, err := freezeSupplementFile(ctx, plan.Abs, dir, content.MaxObjectSize)
		if err != nil {
			return nil, fmt.Errorf("工作区补充包无法冻结：%s：%v", plan.Rel, err)
		}
		frozen = append(frozen, frozenSupplement{plan: plan, sha256: digest, size: info.Size(), modTime: info.ModTime().UnixNano()})
	}
	return frozen, nil
}

// freezeSupplementFile copies one file into dir under its digest and returns the
// digest. The copy is only renamed into place after the size and digest match,
// so a partial write can never be mistaken for a CAS object.
func freezeSupplementFile(ctx context.Context, source, dir string, limit int64) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	file, err := os.Open(source)
	if err != nil {
		return "", err
	}
	defer file.Close()
	temp, err := os.CreateTemp(dir, ".supplement-*")
	if err != nil {
		return "", err
	}
	tempName := temp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = temp.Close()
			_ = os.Remove(tempName)
		}
	}()
	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(temp, hasher), io.LimitReader(file, limit+1))
	if err != nil {
		return "", err
	}
	if written > limit {
		return "", fmt.Errorf("补充包超过对象上限")
	}
	if err := temp.Sync(); err != nil {
		return "", err
	}
	if err := temp.Close(); err != nil {
		return "", err
	}
	digest := hex.EncodeToString(hasher.Sum(nil))
	final := filepath.Join(dir, digest)
	if existing, err := os.Stat(final); err == nil && existing.Size() == written {
		// A deduplicated object is already in place and immutable.
		return digest, nil
	}
	if err := os.Rename(tempName, final); err != nil {
		return "", err
	}
	committed = true
	return digest, nil
}

// recheckSupplements proves every frozen asset still describes its source. It
// compares identity and size rather than rehashing, so a large declared asset
// costs one stat after the freeze.
func recheckSupplements(frozen []frozenSupplement) error {
	for _, item := range frozen {
		info, err := os.Lstat(item.plan.Abs)
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("工作区补充包在采集期间消失：%s", item.plan.Rel)
		}
		if info.Size() != item.size || info.ModTime().UnixNano() != item.modTime {
			return fmt.Errorf("工作区补充包在采集期间发生变化：%s", item.plan.Rel)
		}
	}
	return nil
}

// supplementEntries renders the checkpoint declarations for the frozen assets.
func supplementEntries(frozen []frozenSupplement) []sessions.WorkspaceSupplement {
	if len(frozen) == 0 {
		return nil
	}
	out := make([]sessions.WorkspaceSupplement, 0, len(frozen))
	for _, item := range frozen {
		if item.plan.Mode != 0o644 {
			out = append(out, sessions.WorkspaceSupplement{Path: item.plan.Rel, SHA256: item.sha256, Size: item.size, Mode: item.plan.Mode})
			continue
		}
		out = append(out, sessions.WorkspaceSupplement{Path: item.plan.Rel, SHA256: item.sha256, Size: item.size})
	}
	return out
}

// supplementPlanPaths returns the declaration paths for the capture exclusion.
func supplementPlanPaths(plans []supplementPlan) []string {
	if len(plans) == 0 {
		return nil
	}
	out := make([]string, 0, len(plans))
	for _, plan := range plans {
		out = append(out, plan.Rel)
	}
	return out
}
