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

	atomicfile "agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/platform/safefs"
)

// ApplyRestore writes a verified plan into the target Claude home. It never
// starts an Agent; a nil return is the only signal that the native state is in
// place and #24 may consider a launch.
//
// Files are written to temp files in their destination directory, hashed while
// written, and renamed into place. Companions are written first and the main
// transcript last, so a crash never leaves what looks like a resumable
// session. A repeated apply verifies and skips unchanged destinations.
func (e *Engine) ApplyRestore(ctx context.Context, plan Plan) error {
	if err := checkTargetOS(plan.Target.OS); err != nil {
		return err
	}
	if plan.Target.Home == "" {
		return fmt.Errorf("%w：计划缺少目标配置目录", ErrTargetHomeMissing)
	}
	if len(plan.Files) == 0 {
		return fmt.Errorf("%w：计划没有文件", ErrInvalidManifest)
	}
	adapter, ok := e.For(plan.Manifest.Agent)
	if !ok {
		return fmt.Errorf("%w：%s", ErrUnsupportedAgent, plan.Manifest.Agent)
	}
	if err := adapter.ValidateTarget(plan.Manifest, plan.Target); err != nil {
		return err
	}
	if opaque, isOpaque := adapter.(OpaquePackageAdapter); isOpaque {
		staged := Staged{
			Root:  plan.stagedRoot,
			Files: make(map[string]string, len(plan.Files)),
		}
		manifestFiles := make(map[string]string, len(plan.Manifest.Files))
		for _, mf := range plan.Manifest.Files {
			manifestFiles[mf.Path] = mf.SHA256
		}
		for _, file := range plan.Files {
			if err := ctx.Err(); err != nil {
				return err
			}
			if plan.stagedRoot != "" && !safefs.WithinOrEqual(plan.stagedRoot, file.Source) {
				return fmt.Errorf("%w：暂存文件越界：%s", ErrUnsafePath, file.Source)
			}
			info, err := os.Lstat(file.Source)
			if err != nil {
				return fmt.Errorf("无法读取暂存文件 %s：%w", file.Logical, err)
			}
			if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
				return fmt.Errorf("%w：暂存文件不是普通文件：%s", ErrUnsafePath, file.Logical)
			}
			digest, err := HashFile(file.Source)
			if err != nil {
				return fmt.Errorf("无法校验暂存文件 %s：%w", file.Logical, err)
			}
			if digest != file.SourceSHA {
				return fmt.Errorf("%w：%s 的源内容已变化", ErrPlanChanged, file.Logical)
			}
			if wantSHA, ok := manifestFiles[file.Logical]; !ok || digest != wantSHA {
				return fmt.Errorf("%w：%s", ErrDigestMismatch, file.Logical)
			}
			staged.Files[file.Logical] = file.Source
		}
		if len(staged.Files) != len(plan.Manifest.Files) {
			return fmt.Errorf("%w：计划文件与清单不一致", ErrInvalidManifest)
		}
		return opaque.RestorePackage(ctx, staged, plan.Target)
	}
	for _, dir := range plan.CreateDirs {
		if !safefs.WithinOrEqual(plan.Target.Home, dir) {
			return fmt.Errorf("%w：目录越界：%s", ErrUnsafePath, dir)
		}
		if err := checkDirectory(dir); err != nil {
			return err
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("无法创建目标目录 %s：%w", dir, err)
		}
	}
	for _, file := range plan.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Re-check containment here as well: Apply is the only code that
		// writes, so it must not trust a plan object it did not build.
		if !safefs.WithinOrEqual(plan.Target.Home, file.Dst) {
			return fmt.Errorf("%w：目标文件越界：%s", ErrUnsafePath, file.Dst)
		}
		if file.Skip {
			info, err := os.Lstat(file.Dst)
			if err != nil {
				return fmt.Errorf("无法校验已存在的目标文件 %s：%w", file.Dst, err)
			}
			if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
				return fmt.Errorf("%w：%s 已不是普通文件", ErrUnsafePath, file.Dst)
			}
			digest, err := HashFile(file.Dst)
			if err != nil {
				return fmt.Errorf("无法校验已存在的目标文件 %s：%w", file.Dst, err)
			}
			if digest != file.TargetSHA {
				return fmt.Errorf("%w：%s", ErrPlanChanged, file.Dst)
			}
			continue
		}
		if err := applyFile(ctx, plan, adapter, file); err != nil {
			return err
		}
	}
	return nil
}

func applyFile(ctx context.Context, plan Plan, adapter Adapter, file PlannedFile) error {
	source, err := os.Open(file.Source)
	if err != nil {
		return fmt.Errorf("无法读取暂存文件 %s：%w", file.Logical, err)
	}
	defer source.Close()

	dir := filepath.Dir(file.Dst)
	temp, err := os.CreateTemp(dir, ".agentrepo-state-*")
	if err != nil {
		return fmt.Errorf("无法创建目标临时文件：%w", err)
	}
	tempName := temp.Name()
	defer func() { _ = os.Remove(tempName) }()

	sourceHasher := sha256.New()
	targetHasher := sha256.New()
	counter := &countWriter{}
	reader := io.TeeReader(source, sourceHasher)
	writer := io.MultiWriter(temp, targetHasher, counter)

	if adapter.Transforms(file.Kind) {
		opts := RewriteOptions{
			SessionID:  plan.Manifest.NativeSessionID,
			CLIVersion: plan.Manifest.CLIVersion,
			SourceCWD:  plan.Manifest.SourceCWD,
			SourceOS:   plan.Manifest.SourceOS,
			TargetCWD:  plan.Target.CWD,
		}
		if file.RewriteOptions != nil {
			opts = *file.RewriteOptions
		}
		stats, err := adapter.Rewrite(ctx, writer, reader, opts)
		if err != nil {
			_ = temp.Close()
			return fmt.Errorf("%s：%w", file.Logical, err)
		}
		if file.Kind == adapter.MainKind() && !stats.HasCWD() {
			_ = temp.Close()
			return fmt.Errorf("%w：主记录没有可迁移的 cwd", ErrSessionMismatch)
		}
	} else {
		if _, err := io.Copy(writer, reader); err != nil {
			_ = temp.Close()
			return fmt.Errorf("无法写入 %s：%w", file.Logical, err)
		}
	}

	if got := hex.EncodeToString(sourceHasher.Sum(nil)); got != file.SourceSHA {
		_ = temp.Close()
		return fmt.Errorf("%w：%s 的源内容已变化", ErrPlanChanged, file.Logical)
	}
	if got := hex.EncodeToString(targetHasher.Sum(nil)); got != file.TargetSHA {
		_ = temp.Close()
		return fmt.Errorf("%w：%s 的重写结果与计划不一致", ErrPlanChanged, file.Logical)
	}
	if counter.n != file.Size {
		_ = temp.Close()
		return fmt.Errorf("%w：%s 的大小与计划不一致", ErrPlanChanged, file.Logical)
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return fmt.Errorf("无法刷新目标临时文件：%w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("无法关闭目标临时文件：%w", err)
	}

	info, err := os.Lstat(file.Dst)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("%w：%s 已不是普通文件", ErrTargetCollision, file.Dst)
		}
		digest, hashErr := HashFile(file.Dst)
		if hashErr != nil {
			return fmt.Errorf("无法校验目标文件 %s：%w", file.Dst, hashErr)
		}
		if digest == file.TargetSHA {
			return nil
		}
		if !plan.Target.ReplaceExisting || file.PreviousSHA == "" {
			return fmt.Errorf("%w：%s", ErrTargetCollision, file.Dst)
		}
		if digest != file.PreviousSHA {
			return fmt.Errorf("%w：%s", ErrPlanChanged, file.Dst)
		}
	case errors.Is(err, os.ErrNotExist):
		if file.PreviousSHA != "" {
			return fmt.Errorf("%w：%s", ErrPlanChanged, file.Dst)
		}
	default:
		return fmt.Errorf("无法检查目标文件 %s：%w", file.Dst, err)
	}
	if err := atomicfile.Replace(tempName, file.Dst); err != nil {
		return fmt.Errorf("无法替换目标文件 %s：%w", file.Dst, err)
	}
	bestEffortSyncDir(dir)
	return nil
}

// bestEffortSyncDir flushes the directory entry after a rename where the
// platform supports it. Windows has no directory fsync.
func bestEffortSyncDir(dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	handle, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = handle.Sync()
	_ = handle.Close()
}
