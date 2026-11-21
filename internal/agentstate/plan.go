package agentstate

import (
	"agentrepo/internal/platform/safefs"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// PlannedFile is one verified source-to-target mapping. TargetSHA is the hash
// of the exact bytes that must land at Dst.
type PlannedFile struct {
	Logical        string
	Source         string
	Dst            string
	Kind           string
	SourceSHA      string
	TargetSHA      string
	Size           int64
	Skip           bool
	PreviousSHA    string
	RewriteOptions *RewriteOptions
}

// Plan is the complete, verified restore intent. PlanRestore produces it
// without writing to the target; ApplyRestore executes it.
type Plan struct {
	Manifest   Manifest
	Target     Target
	ProjectDir string
	Files      []PlannedFile
	CreateDirs []string
	// Warnings are non-blocking notes, such as a target CLI older than the
	// source. Callers should surface them but must still apply the plan.
	Warnings   []string
	stagedRoot string
}

// verifiedTargetOS lists the platforms the real probe has covered. A macOS
// source manifest is accepted, but restoring on macOS stays blocked until the
// documented probe runs there.
var verifiedTargetOS = map[string]bool{"windows": true, "linux": true}

func checkTargetOS(os string) error {
	if os != runtime.GOOS {
		return fmt.Errorf("%w：计划为 %s，当前为 %s", ErrTargetOSMismatch, os, runtime.GOOS)
	}
	if !verifiedTargetOS[os] {
		return fmt.Errorf("%w：尚未在 %s 上验证原生恢复", ErrTargetOSMismatch, os)
	}
	return nil
}

// PlanRestore verifies the package against the target and computes every
// target path and hash. It performs no writes, so a blocked restore leaves the
// target untouched.
func (e *Engine) PlanRestore(manifest Manifest, staged Staged, target Target) (Plan, error) {
	var plan Plan
	if err := e.ValidateManifest(manifest); err != nil {
		return plan, err
	}
	adapter, ok := e.For(manifest.Agent)
	if !ok {
		return plan, fmt.Errorf("%w：%s", ErrUnsupportedAgent, manifest.Agent)
	}
	if err := checkTargetOS(target.OS); err != nil {
		return plan, err
	}
	version, ok := adapter.ParseVersion(target.AgentVersion)
	if !ok {
		return plan, fmt.Errorf("%w：目标版本 %q 无法解析", ErrCLIVersionIncompatible, target.AgentVersion)
	}
	if !VersionInRange(adapter, version) {
		return plan, fmt.Errorf("%w：%s", ErrCLIVersionIncompatible, version)
	}
	var warnings []string
	if sourceVersion, ok := ParseVersion(manifest.CLIVersion); ok && version.Compare(sourceVersion) < 0 {
		warnings = append(warnings, fmt.Sprintf("目标 CLI %s 低于记录写入版本 %s，恢复可能不完整", version, sourceVersion))
	}
	if target.Home == "" {
		return plan, fmt.Errorf("%w：未配置 %s 配置目录", ErrTargetHomeMissing, manifest.Agent)
	}
	homeInfo, err := os.Lstat(target.Home)
	if err != nil {
		return plan, fmt.Errorf("%w：%s", ErrTargetHomeMissing, target.Home)
	}
	if homeInfo.Mode()&os.ModeSymlink != 0 || !homeInfo.IsDir() {
		return plan, fmt.Errorf("%w：%s 不是普通目录", ErrTargetHomeMissing, target.Home)
	}
	if target.CWD == "" || !filepath.IsAbs(target.CWD) {
		return plan, fmt.Errorf("%w：%q 不是绝对路径", ErrTargetCWDMissing, target.CWD)
	}
	cwdInfo, err := os.Stat(target.CWD)
	if err != nil || !cwdInfo.IsDir() {
		return plan, fmt.Errorf("%w：%s", ErrTargetCWDMissing, target.CWD)
	}
	if !target.AuthReady {
		detail := target.AuthDetail
		if detail == "" {
			detail = "请先在目标设备完成 " + manifest.Agent + " 原生登录"
		}
		return plan, fmt.Errorf("%w：%s", ErrAuthNotReady, detail)
	}
	resolvedCWD, err := filepath.Abs(target.CWD)
	if err != nil {
		return plan, fmt.Errorf("%w：%v", ErrTargetCWDMissing, err)
	}
	resolvedCWD, err = filepath.EvalSymlinks(resolvedCWD)
	if err != nil {
		return plan, fmt.Errorf("%w：%v", ErrTargetCWDMissing, err)
	}
	target.CWD = resolvedCWD
	if err := adapter.ValidateTarget(manifest, target); err != nil {
		return plan, err
	}

	if staged.Root == "" {
		return plan, errors.New("暂存目录为空")
	}
	projectDir, err := adapter.TargetRoot(target.Home, resolvedCWD)
	if err != nil {
		return plan, err
	}
	_, isOpaque := adapter.(OpaquePackageAdapter)
	// An opaque adapter's restore target is the home itself; per-file
	// containment is the adapter's responsibility.
	if (!isOpaque && projectDir == target.Home) || !safefs.WithinOrEqual(target.Home, projectDir) {
		return plan, fmt.Errorf("%w：目标根目录越界：%s", ErrUnsafePath, projectDir)
	}
	attachmentRewrites, err := AttachmentRewritesFor(manifest, projectDir)
	if err != nil {
		return plan, err
	}
	var preparation RestorePreparation
	if restorer, ok := adapter.(PackageRestorer); ok {
		if err := verifyStagedFiles(manifest, staged); err != nil {
			return plan, err
		}
		preparation, err = restorer.PrepareRestore(manifest, staged, target)
		if err != nil {
			return plan, err
		}
	}
	for _, root := range preparation.TargetRoots {
		if root == target.Home || !safefs.WithinOrEqual(target.Home, root) {
			return plan, fmt.Errorf("%w：附加目标根目录越界", ErrUnsafePath)
		}
	}

	planned := make([]PlannedFile, 0, len(manifest.Files))
	for _, mf := range manifest.Files {
		dst := ""
		if !isOpaque {
			if mf.Kind == KindAttachment {
				// Attachments live only below the adapter's target root, in the
				// dedicated namespace. No adapter path or native auth path applies.
				dst = filepath.Join(projectDir, filepath.FromSlash(mf.Path))
			} else {
				rel, err := adapter.TargetRel(manifest, mf.Path, resolvedCWD)
				if err != nil {
					return plan, err
				}
				dst = filepath.Join(target.Home, filepath.FromSlash(rel))
			}
			contained := safefs.WithinOrEqual(projectDir, dst)
			for _, root := range preparation.TargetRoots {
				contained = contained || safefs.WithinOrEqual(root, dst)
			}
			if !contained {
				return plan, fmt.Errorf("%w：目标路径越界：%s", ErrUnsafePath, dst)
			}
		}

		source, ok := staged.Files[mf.Path]
		if !ok {
			return plan, fmt.Errorf("%w：清单文件未暂存：%s", ErrInvalidManifest, mf.Path)
		}
		if !safefs.WithinOrEqual(staged.Root, source) {
			return plan, fmt.Errorf("%w：暂存文件越界：%s", ErrUnsafePath, source)
		}
		info, err := os.Lstat(source)
		if err != nil {
			return plan, fmt.Errorf("无法读取暂存文件 %s：%w", mf.Path, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return plan, fmt.Errorf("%w：暂存文件不是普通文件：%s", ErrUnsafePath, mf.Path)
		}
		if mf.Kind == KindAttachment {
			declared, ok := AttachmentByPath(manifest, mf.Path)
			if !ok || declared.Size != info.Size() {
				return plan, ManifestError("附件 %s 的大小与声明不一致", mf.Path)
			}
		}
		digest, err := HashFile(source)
		if err != nil {
			return plan, fmt.Errorf("无法校验暂存文件 %s：%w", mf.Path, err)
		}
		if digest != mf.SHA256 {
			return plan, fmt.Errorf("%w：%s", ErrDigestMismatch, mf.Path)
		}

		pf := PlannedFile{
			Logical:   mf.Path,
			Source:    source,
			Dst:       dst,
			Kind:      mf.Kind,
			SourceSHA: mf.SHA256,
		}
		if !isOpaque && adapter.Transforms(mf.Kind) {
			opts := RewriteOptions{SessionID: manifest.NativeSessionID, CLIVersion: manifest.CLIVersion, SourceCWD: manifest.SourceCWD, SourceOS: manifest.SourceOS, TargetCWD: resolvedCWD, AttachmentMode: AttachmentAllowDeclared}
			if specific, ok := preparation.Options[mf.Path]; ok {
				opts = specific
			}
			opts.AttachmentMode = AttachmentAllowDeclared
			if len(opts.Attachments) == 0 && len(attachmentRewrites[mf.Path]) > 0 {
				opts.Attachments = attachmentRewrites[mf.Path]
			}
			pf.RewriteOptions = &opts
			targetSHA, size, stats, err := targetRewriteOptions(source, adapter, opts)
			if err != nil {
				return plan, fmt.Errorf("%s：%w", mf.Path, err)
			}
			if mf.Kind == adapter.MainKind() && !stats.HasCWD() {
				return plan, fmt.Errorf("%w：主记录没有可迁移的 cwd", ErrSessionMismatch)
			}
			pf.TargetSHA = targetSHA
			pf.Size = size
		} else {
			pf.TargetSHA = mf.SHA256
			pf.Size = info.Size()
		}
		if !isOpaque {
			skip, err := checkDestination(dst, pf.TargetSHA)
			if err != nil && target.ReplaceExisting && errors.Is(err, ErrTargetCollision) {
				info, statErr := os.Lstat(dst)
				if statErr == nil && info.Mode().IsRegular() {
					pf.PreviousSHA, err = HashFile(dst)
				}
			}
			if err != nil {
				return plan, err
			}
			pf.Skip = skip
		}
		planned = append(planned, pf)
	}

	// Attachments first, then companions and dependency bases, and the main
	// record last: an interrupted apply is never mistaken for a resumable
	// session.
	rank := func(file PlannedFile) int {
		switch {
		case file.Kind == KindAttachment:
			return 0
		case file.Kind == adapter.MainKind():
			return 2
		default:
			return 1
		}
	}
	sort.SliceStable(planned, func(i, j int) bool {
		ri, rj := rank(planned[i]), rank(planned[j])
		if ri != rj {
			return ri < rj
		}
		return planned[i].Logical < planned[j].Logical
	})
	if len(preparation.Order) != 0 {
		ordered := make([]string, 0, len(planned))
		for _, file := range planned {
			if file.Kind == KindAttachment {
				ordered = append(ordered, file.Logical)
			}
		}
		ordered = append(ordered, preparation.Order...)
		if len(ordered) != len(planned) {
			return plan, ManifestError("原生依赖写入顺序不完整")
		}
		positions := map[string]int{}
		for i, logical := range ordered {
			if _, exists := positions[logical]; exists {
				return plan, ManifestError("原生依赖写入顺序重复")
			}
			positions[logical] = i
		}
		for _, f := range planned {
			if _, ok := positions[f.Logical]; !ok {
				return plan, ManifestError("原生依赖写入顺序缺少文件")
			}
		}
		sort.SliceStable(planned, func(i, j int) bool { return positions[planned[i].Logical] < positions[planned[j].Logical] })
		if planned[len(planned)-1].Kind != adapter.MainKind() {
			return plan, ManifestError("主记录必须最后写入")
		}
	}

	var dirList []string
	if !isOpaque {
		dirs := map[string]bool{}
		// Every directory from the adapter's target root up to (not including) the
		// home is checked, so a symlink swapped in for an intermediate root such as
		// projects/ is rejected before MkdirAll follows it.
		for dir := projectDir; dir != target.Home && safefs.WithinOrEqual(target.Home, dir); dir = filepath.Dir(dir) {
			dirs[dir] = true
		}
		for _, f := range planned {
			for dir := filepath.Dir(f.Dst); !dirs[dir] && dir != target.Home && safefs.WithinOrEqual(target.Home, dir); dir = filepath.Dir(dir) {
				dirs[dir] = true
			}
		}
		dirList = make([]string, 0, len(dirs))
		for dir := range dirs {
			dirList = append(dirList, dir)
		}
		sort.Slice(dirList, func(i, j int) bool {
			di, dj := strings.Count(dirList[i], string(filepath.Separator)), strings.Count(dirList[j], string(filepath.Separator))
			if di != dj {
				return di < dj
			}
			return dirList[i] < dirList[j]
		})
		for _, dir := range dirList {
			if err := checkDirectory(dir); err != nil {
				return plan, err
			}
		}
	}

	plan.Manifest = manifest
	plan.Target = target
	plan.ProjectDir = projectDir
	plan.Files = planned
	plan.CreateDirs = dirList
	plan.Warnings = warnings
	plan.stagedRoot = staged.Root
	return plan, nil
}

func checkDirectory(dir string) error {
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("无法检查目标目录 %s：%w", dir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("%w：%s 不是普通目录", ErrTargetCollision, dir)
	}
	return nil
}

func checkDestination(dst, targetSHA string) (bool, error) {
	info, err := os.Lstat(dst)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("无法检查目标文件 %s：%w", dst, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("%w：%s 是符号链接", ErrUnsafePath, dst)
	}
	if !info.Mode().IsRegular() {
		return false, fmt.Errorf("%w：%s 不是普通文件", ErrTargetCollision, dst)
	}
	digest, err := HashFile(dst)
	if err != nil {
		return false, fmt.Errorf("无法校验目标文件 %s：%w", dst, err)
	}
	if digest == targetSHA {
		return true, nil
	}
	return false, fmt.Errorf("%w：%s", ErrTargetCollision, dst)
}

func targetRewrite(source string, manifest Manifest, targetCWD string, adapter Adapter) (string, int64, RewriteStats, error) {
	return targetRewriteOptions(source, adapter, RewriteOptions{SessionID: manifest.NativeSessionID, CLIVersion: manifest.CLIVersion, SourceCWD: manifest.SourceCWD, SourceOS: manifest.SourceOS, TargetCWD: targetCWD})
}

func targetRewriteOptions(source string, adapter Adapter, opts RewriteOptions) (string, int64, RewriteStats, error) {
	file, err := os.Open(source)
	if err != nil {
		return "", 0, RewriteStats{}, err
	}
	defer file.Close()
	hasher := sha256.New()
	counter := &countWriter{}
	stats, err := adapter.Rewrite(context.Background(), io.MultiWriter(hasher, counter), file, opts)
	if err != nil {
		return "", 0, stats, err
	}
	return hex.EncodeToString(hasher.Sum(nil)), counter.n, stats, nil
}

func verifyStagedFiles(m Manifest, staged Staged) error {
	for _, f := range m.Files {
		path, ok := staged.Files[f.Path]
		if !ok {
			return ManifestError("清单文件未暂存：%s", f.Path)
		}
		if !safefs.WithinOrEqual(staged.Root, path) {
			return fmt.Errorf("%w：暂存路径越界", ErrUnsafePath)
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%w：暂存文件不是普通文件", ErrUnsafePath)
		}
		digest, err := HashFile(path)
		if err != nil {
			return err
		}
		if digest != f.SHA256 {
			return fmt.Errorf("%w：%s", ErrDigestMismatch, f.Path)
		}
	}
	return nil
}

type countWriter struct{ n int64 }

func (w *countWriter) Write(p []byte) (int, error) {
	w.n += int64(len(p))
	return len(p), nil
}

func IsTranscriptKind(kind string) bool {
	return kind == KindTranscript || kind == KindSubagentTranscript
}
