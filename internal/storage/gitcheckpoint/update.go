package gitcheckpoint

import (
	"context"
	"errors"
	"os"
)

// Update fetches the immutable checkpoint and updates the bound working directory.
// Branch refs and unrelated ignored files are preserved. Unsaved edits block it.
func Update(ctx context.Context, dir, remote, ref, commit string, savedCommits ...string) error {
	if err := Verify(ctx, dir, remote, ref, commit); err != nil {
		return err
	}
	return checkoutBound(ctx, repository{dir: dir}, commit, savedCommits...)
}

// UpdateBundle imports a previously verified legacy bundle into the same binding.
func UpdateBundle(ctx context.Context, dir, bundle, ref, commit string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	r := repository{dir: dir}
	if _, err := r.run(ctx, nil, "rev-parse", "--git-dir"); err != nil {
		if _, err := r.run(ctx, nil, "init"); err != nil {
			return err
		}
	}
	if err := fetch(ctx, r, bundle, ref, commit); err != nil {
		return err
	}
	return checkoutBound(ctx, r, commit)
}

func checkoutBound(ctx context.Context, r repository, commit string, savedCommits ...string) error {
	tree, err := r.run(ctx, nil, "rev-parse", "--verify", commit+"^{tree}")
	if err != nil {
		return err
	}
	status, err := r.run(ctx, nil, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return err
	}
	if status != "" {
		// A stopped run's WIP may already be exactly the saved checkpoint. In
		// content mode it is safe to adopt that index without rewriting files.
		snapshot, err := Capture(ctx, r.dir)
		if err != nil {
			return err
		}
		matched := ""
		for _, saved := range append([]string{commit}, savedCommits...) {
			if !oid.MatchString(saved) {
				continue
			}
			if savedTree, e := r.run(ctx, nil, "rev-parse", "--verify", saved+"^{tree}"); e == nil && savedTree == snapshot.Tree {
				matched = saved
				break
			}
		}
		if matched == "" {
			return errors.New("工作区含有未保存的修改，已保留现场；请先保存或处理修改后重试")
		}
		if _, err := r.run(ctx, nil, "read-tree", matched); err != nil {
			return err
		}
		if _, err := r.run(ctx, nil, "checkout", "--detach", "--no-overwrite-ignore", matched); err != nil {
			return err
		}
	}
	// Git refuses ignored files that would be overwritten as well as local
	// conflicts. No force/reset/clean is used, and the old branch stays intact.
	if _, err := r.run(ctx, nil, "checkout", "--detach", "--no-overwrite-ignore", commit); err != nil {
		return err
	}
	actual, err := Capture(ctx, r.dir)
	if err != nil {
		return err
	}
	if actual.Tree != tree {
		return errors.New("更新后的工作区内容与检查点不符")
	}
	return nil
}
