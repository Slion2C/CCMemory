package agentstate

import (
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
	Logical   string
	Source    string
	Dst       string
	Kind      string
	SourceSHA string
	TargetSHA string
	Size      int64
	Skip      bool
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
	Warnings []string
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
func PlanRestore(manifest Manifest, staged Staged, target Target) (Plan, error) {
	var plan Plan
	if err := ValidateManifest(manifest); err != nil {
		return plan, err
	}
	if err := checkTargetOS(target.OS); err != nil {
		return plan, err
	}
	version, ok := ParseVersion(target.AgentVersion)
	if !ok {
		return plan, fmt.Errorf("%w：目标版本 %q 无法解析", ErrCLIVersionIncompatible, target.AgentVersion)
	}
	if !SupportedVersion(version) {
		return plan, fmt.Errorf("%w：%s", ErrCLIVersionIncompatible, version)
	}
	var warnings []string
	if sourceVersion, ok := ParseVersion(manifest.CLIVersion); ok && version.Compare(sourceVersion) < 0 {
		warnings = append(warnings, fmt.Sprintf("目标 CLI %s 低于记录写入版本 %s，恢复可能不完整", version, sourceVersion))
	}
	if target.Home == "" {
		return plan, fmt.Errorf("%w：未配置 Claude 配置目录", ErrTargetHomeMissing)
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
			detail = "请先运行 claude auth login"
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

	if staged.Root == "" {
		return plan, errors.New("暂存目录为空")
	}
	projectDir := filepath.Join(target.Home, "projects", EncodeProjectDir(resolvedCWD))

	planned := make([]PlannedFile, 0, len(manifest.Files))
	for _, mf := range manifest.Files {
		rest, ok := cutProjectPrefix(mf.Path, manifest.SourceProjectDir, manifest.SourceOS)
		if !ok || rest == "" {
			return plan, manifestError("文件 %s 不在项目目录下", mf.Path)
		}
		var dst string
		if mf.Kind == KindTranscript {
			if rest != manifest.NativeSessionID+".jsonl" {
				return plan, manifestError("主记录路径 %s 与会话 ID 不一致", mf.Path)
			}
			dst = filepath.Join(projectDir, rest)
		} else {
			if !strings.HasPrefix(rest, manifest.NativeSessionID+"/") {
				return plan, manifestError("伴随文件 %s 不在会话目录下", mf.Path)
			}
			dst = filepath.Join(projectDir, filepath.FromSlash(rest))
		}
		if !withinDir(projectDir, dst) {
			return plan, fmt.Errorf("%w：目标路径越界：%s", ErrUnsafePath, dst)
		}

		source, ok := staged.Files[mf.Path]
		if !ok {
			return plan, fmt.Errorf("%w：清单文件未暂存：%s", ErrInvalidManifest, mf.Path)
		}
		if !withinDir(staged.Root, source) {
			return plan, fmt.Errorf("%w：暂存文件越界：%s", ErrUnsafePath, source)
		}
		info, err := os.Lstat(source)
		if err != nil {
			return plan, fmt.Errorf("无法读取暂存文件 %s：%w", mf.Path, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return plan, fmt.Errorf("%w：暂存文件不是普通文件：%s", ErrUnsafePath, mf.Path)
		}
		digest, err := hashFile(source)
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
		if isTranscriptKind(mf.Kind) {
			targetSHA, size, stats, err := targetRewrite(source, manifest, resolvedCWD)
			if err != nil {
				return plan, fmt.Errorf("%s：%w", mf.Path, err)
			}
			if mf.Kind == KindTranscript && !stats.HasCWD() {
				return plan, fmt.Errorf("%w：主记录没有任何顶层 cwd", ErrSessionMismatch)
			}
			pf.TargetSHA = targetSHA
			pf.Size = size
		} else {
			pf.TargetSHA = mf.SHA256
			pf.Size = info.Size()
		}
		skip, err := checkDestination(dst, pf.TargetSHA)
		if err != nil {
			return plan, err
		}
		pf.Skip = skip
		planned = append(planned, pf)
	}

	// Companions first and the main transcript last: an interrupted apply is
	// never mistaken for a resumable session.
	sort.SliceStable(planned, func(i, j int) bool {
		iMain := planned[i].Kind == KindTranscript
		jMain := planned[j].Kind == KindTranscript
		if iMain != jMain {
			return !iMain
		}
		return planned[i].Logical < planned[j].Logical
	})

	dirs := map[string]bool{}
	for _, f := range planned {
		for dir := filepath.Dir(f.Dst); dir != target.Home; dir = filepath.Dir(dir) {
			dirs[dir] = true
			if dir == projectDir {
				break
			}
		}
	}
	dirs[projectDir] = true
	// Include the projects root so a symlink swapped in for it is rejected
	// before MkdirAll follows it.
	dirs[filepath.Join(target.Home, "projects")] = true
	dirList := make([]string, 0, len(dirs))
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

	plan.Manifest = manifest
	plan.Target = target
	plan.ProjectDir = projectDir
	plan.Files = planned
	plan.CreateDirs = dirList
	plan.Warnings = warnings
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
	digest, err := hashFile(dst)
	if err != nil {
		return false, fmt.Errorf("无法校验目标文件 %s：%w", dst, err)
	}
	if digest == targetSHA {
		return true, nil
	}
	return false, fmt.Errorf("%w：%s", ErrTargetCollision, dst)
}

func targetRewrite(source string, manifest Manifest, targetCWD string) (string, int64, RewriteStats, error) {
	file, err := os.Open(source)
	if err != nil {
		return "", 0, RewriteStats{}, err
	}
	defer file.Close()
	hasher := sha256.New()
	counter := &countWriter{}
	stats, err := rewriteTranscript(context.Background(), file, io.MultiWriter(hasher, counter), RewriteOptions{
		SourceCWD: manifest.SourceCWD,
		SourceOS:  manifest.SourceOS,
		TargetCWD: targetCWD,
	})
	if err != nil {
		return "", 0, stats, err
	}
	return hex.EncodeToString(hasher.Sum(nil)), counter.n, stats, nil
}

type countWriter struct{ n int64 }

func (w *countWriter) Write(p []byte) (int, error) {
	w.n += int64(len(p))
	return len(p), nil
}

func isTranscriptKind(kind string) bool {
	return kind == KindTranscript || kind == KindSubagentTranscript
}
