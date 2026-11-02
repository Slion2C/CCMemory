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
)

// FetchFunc copies one content-addressed object to dest. The caller supplies
// the transport; the restore stages only verified bytes.
type FetchFunc func(ctx context.Context, digest, dest string) error

// Staged is a verified local copy of one package. The caller owns cleanup of
// Root.
type Staged struct {
	Root  string
	Files map[string]string // logical path -> staged file
}

// Stage fetches every manifest object into a private temporary tree and
// verifies its hash. It never writes to the target Claude home.
func (e *Engine) Stage(ctx context.Context, manifest Manifest, root string, fetch FetchFunc) (Staged, error) {
	if err := e.ValidateManifest(manifest); err != nil {
		return Staged{}, err
	}
	if fetch == nil {
		return Staged{}, errors.New("未提供取回函数")
	}
	if root == "" {
		root = os.TempDir()
	}
	dir, err := os.MkdirTemp(root, "agentstate-stage-")
	if err != nil {
		return Staged{}, fmt.Errorf("无法创建暂存目录：%w", err)
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.RemoveAll(dir)
		}
	}()

	staged := Staged{Root: dir, Files: make(map[string]string, len(manifest.Files))}
	for _, f := range manifest.Files {
		if err := ctx.Err(); err != nil {
			return Staged{}, err
		}
		dest := filepath.Join(dir, filepath.FromSlash(f.Path))
		if !WithinDir(dir, dest) {
			return Staged{}, fmt.Errorf("%w：暂存路径越界：%s", ErrUnsafePath, f.Path)
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			return Staged{}, fmt.Errorf("无法创建暂存子目录：%w", err)
		}
		if err := fetch(ctx, f.SHA256, dest); err != nil {
			return Staged{}, fmt.Errorf("无法取回 %s：%w", f.Path, err)
		}
		info, err := os.Lstat(dest)
		if err != nil {
			return Staged{}, fmt.Errorf("无法检查暂存文件 %s：%w", f.Path, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return Staged{}, fmt.Errorf("%w：暂存文件不是普通文件：%s", ErrUnsafePath, f.Path)
		}
		digest, err := HashFile(dest)
		if err != nil {
			return Staged{}, fmt.Errorf("无法校验暂存文件 %s：%w", f.Path, err)
		}
		if digest != f.SHA256 {
			return Staged{}, fmt.Errorf("%w：%s", ErrDigestMismatch, f.Path)
		}
		staged.Files[f.Path] = dest
	}
	keep = true
	return staged, nil
}

func HashFile(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hasher := sha256.New()
	if _, err := io.Copy(hasher, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func WithinDir(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel != ".." && !filepath.IsAbs(rel) && !startsWithParent(rel)
}

func startsWithParent(rel string) bool {
	return len(rel) >= 3 && rel[:3] == ".."+string(filepath.Separator)
}
