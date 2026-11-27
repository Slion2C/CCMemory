package gitcheckpoint

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// Git LFS support is opt-in and explicit. A checkpoint commit is not a ref, so
// the objects it points at are named directly instead of being inferred from a
// branch: `git lfs push <remote>` without an object list would push unrelated
// objects, and `--all` would publish branches the user never asked to publish.

// lfsPointerHeader is the first line of a Git LFS pointer file.
const lfsPointerHeader = "version https://git-lfs.github.com/spec/v1"

// lfsOIDPrefix starts the object id line of a pointer file.
const lfsOIDPrefix = "oid sha256:"

// PushLFS publishes the objects a snapshot's pointers name. It must run before
// the checkpoint ref is published, so a fetched ref never names a missing
// object.
func PushLFS(ctx context.Context, dir, remote, commit string) error {
	r := repository{dir: dir}
	if err := requireLFS(ctx, r); err != nil {
		return err
	}
	oids, err := lfsObjectIDs(ctx, r, commit)
	if err != nil || len(oids) == 0 {
		return err
	}
	if _, err := r.run(ctx, nil, append([]string{"lfs", "push", "--object-id", remote}, oids...)...); err != nil {
		return fmt.Errorf("推送 Git LFS 对象失败：%w", err)
	}
	return nil
}

// FetchLFS downloads the objects a snapshot's pointers name and configures the
// local filter so a checkout smudges them. The target is a private scratch
// repository, so `lfs install --local` changes nothing outside it. The commit
// is passed as the ref: git-lfs resolves it and fetches exactly the objects it
// references.
func FetchLFS(ctx context.Context, dir, remote, commit string) error {
	r := repository{dir: dir}
	if err := requireLFS(ctx, r); err != nil {
		return err
	}
	if _, err := r.run(ctx, nil, "lfs", "install", "--local"); err != nil {
		return fmt.Errorf("配置 Git LFS 失败：%w", err)
	}
	if _, err := r.run(ctx, nil, "lfs", "fetch", remote, commit); err != nil {
		return fmt.Errorf("获取 Git LFS 对象失败：%w", err)
	}
	return nil
}

// requireLFS proves the client exists before a checkpoint depends on it.
func requireLFS(ctx context.Context, r repository) error {
	if _, err := r.run(ctx, nil, "lfs", "version"); err != nil {
		return errors.New("检查点暂不支持 Git LFS：本机未安装 git-lfs")
	}
	return nil
}

// lfsObjectIDs returns the distinct LFS object ids the commit's pointer files
// name. It reads the committed blobs, never the worktree.
func lfsObjectIDs(ctx context.Context, r repository, commit string) ([]string, error) {
	paths, err := lfsPointerPaths(ctx, r, commit)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(paths))
	oids := make([]string, 0, len(paths))
	for _, path := range paths {
		raw, err := r.run(ctx, nil, "cat-file", "blob", commit+":"+path)
		if err != nil {
			return nil, err
		}
		for _, line := range strings.Split(raw, "\n") {
			oid, ok := strings.CutPrefix(strings.TrimSpace(line), lfsOIDPrefix)
			if !ok || oid == "" || seen[oid] {
				continue
			}
			seen[oid] = true
			oids = append(oids, oid)
		}
	}
	return oids, nil
}

// lfsPointerPaths lists the commit's pointer files. git grep exits 1 when the
// tree carries no match, which is not an error here.
func lfsPointerPaths(ctx context.Context, r repository, commit string) ([]string, error) {
	out, err := r.run(ctx, nil, "grep", "-I", "-l", "-z", "-e", "^"+lfsPointerHeader+"$", commit, "--", ".")
	if err != nil {
		var status *exec.ExitError
		if errors.As(err, &status) && status.ExitCode() == 1 {
			return nil, nil
		}
		return nil, err
	}
	prefix := commit + ":"
	var paths []string
	for _, entry := range strings.Split(strings.TrimSuffix(out, "\x00"), "\x00") {
		if entry == "" {
			continue
		}
		paths = append(paths, strings.TrimPrefix(entry, prefix))
	}
	return paths, nil
}
