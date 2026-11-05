// Package gitcheckpoint captures Git content using a disposable index.
package gitcheckpoint

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

type Snapshot struct {
	Head     string
	Tree     string
	Commit   string
	Included []string
	Excluded []string
}

type repository struct{ dir, index string }

func (r repository) run(ctx context.Context, input []byte, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = r.dir
	for _, env := range os.Environ() {
		key, _, _ := strings.Cut(strings.ToUpper(env), "=")
		switch key {
		case "GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NAMESPACE":
			continue
		}
		cmd.Env = append(cmd.Env, env)
	}
	cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")
	if r.index != "" {
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+r.index)
	}
	cmd.Stdin = bytes.NewReader(input)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %w %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

func Capture(ctx context.Context, dir string) (Snapshot, error) {
	r := repository{dir: dir}
	root, err := r.run(ctx, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return Snapshot{}, err
	}
	r.dir = root
	head, err := r.run(ctx, nil, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return Snapshot{}, err
	}
	index, err := r.run(ctx, nil, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return Snapshot{}, err
	}
	temp, err := os.MkdirTemp("", "agentrepo-index-")
	if err != nil {
		return Snapshot{}, err
	}
	defer os.RemoveAll(temp)
	raw, err := os.ReadFile(index)
	if err != nil {
		return Snapshot{}, err
	}
	r.index = filepath.Join(temp, "index")
	if err = os.WriteFile(r.index, raw, 0600); err != nil {
		return Snapshot{}, err
	}
	flags, err := r.run(ctx, nil, "ls-files", "-v", "-z")
	if err != nil {
		return Snapshot{}, err
	}
	for _, entry := range strings.Split(flags, "\x00") {
		if len(entry) > 1 && entry[0] != 'H' {
			return Snapshot{}, fmt.Errorf("Git 特殊索引状态需要先处理：%s", entry)
		}
	}
	paths, err := r.run(ctx, nil, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return Snapshot{}, err
	}
	if _, err = r.run(ctx, nil, "-c", "core.splitIndex=false", "add", "-A", "--", "."); err != nil {
		return Snapshot{}, err
	}
	entries, err := r.run(ctx, nil, "ls-files", "--stage", "-z")
	if err != nil {
		return Snapshot{}, err
	}
	var names bytes.Buffer
	for _, entry := range strings.Split(entries, "\x00") {
		if entry == "" {
			continue
		}
		mode, path, ok := strings.Cut(entry, "\t")
		if !ok {
			return Snapshot{}, errors.New("malformed Git index")
		}
		if strings.HasPrefix(mode, "160000 ") {
			return Snapshot{}, fmt.Errorf("检查点暂不支持 Git 子模块: %s", path)
		}
		names.WriteString(path)
		names.WriteByte(0)
	}
	attrs, err := r.run(ctx, names.Bytes(), "check-attr", "--cached", "--stdin", "-z", "filter")
	if err != nil {
		return Snapshot{}, err
	}
	fields := strings.Split(attrs, "\x00")
	for i := 0; i+2 < len(fields); i += 3 {
		if fields[i+2] == "lfs" {
			return Snapshot{}, fmt.Errorf("检查点暂不支持 Git LFS: %s", fields[i])
		}
	}
	_, err = r.run(ctx, nil, "grep", "--cached", "-I", "-q", "-e", "^version https://git-lfs[.]github[.]com/spec/v1$", "--", ".")
	if err == nil {
		return Snapshot{}, errors.New("检查点暂不支持 Git LFS 指针")
	}
	var status *exec.ExitError
	if !errors.As(err, &status) || status.ExitCode() != 1 {
		return Snapshot{}, err
	}
	tree, err := r.run(ctx, nil, "write-tree")
	if err != nil {
		return Snapshot{}, err
	}
	// Hash a canonical commit so retries of identical content name the same object.
	body := fmt.Sprintf("tree %s\nparent %s\nauthor AgentRepo <checkpoint@agentrepo.local> 1 +0000\ncommitter AgentRepo <checkpoint@agentrepo.local> 1 +0000\n\nAgentRepo workspace checkpoint\n", tree, head)
	commit, err := r.run(ctx, []byte(body), "hash-object", "-w", "-t", "commit", "--stdin")
	if err != nil {
		return Snapshot{}, err
	}
	var included []string
	if paths != "" {
		included = strings.Split(strings.TrimSuffix(paths, "\x00"), "\x00")
	}
	ignored, err := r.run(ctx, nil, "ls-files", "--others", "--ignored", "--exclude-standard", "--directory", "-z")
	if err != nil {
		return Snapshot{}, err
	}
	var excluded []string
	if ignored != "" {
		excluded = strings.Split(strings.TrimSuffix(ignored, "\x00"), "\x00")
	}
	return Snapshot{Head: head, Tree: tree, Commit: commit, Included: included, Excluded: excluded}, nil
}

// PushRemote follows the configured push target without applying branch refspecs.
func PushRemote(ctx context.Context, dir string) (string, error) {
	r := repository{dir: dir}
	branch, err := r.run(ctx, nil, "symbolic-ref", "--short", "-q", "HEAD")
	keys := []string{"remote.pushDefault"}
	if err == nil {
		keys = []string{"branch." + branch + ".pushRemote", "remote.pushDefault", "branch." + branch + ".remote"}
	}
	for _, key := range keys {
		v, err := r.run(ctx, nil, "config", "--get", key)
		if err == nil {
			return v, nil
		}
		var status *exec.ExitError
		if !errors.As(err, &status) || status.ExitCode() != 1 {
			return "", err
		}
	}
	return "origin", nil
}

var oid = regexp.MustCompile("^(?:[a-f0-9]{40}|[a-f0-9]{64})$")

func validate(ctx context.Context, r repository, remote, ref, commit string) error {
	if !oid.MatchString(commit) || !strings.HasPrefix(ref, "refs/agentrepo/checkpoints/") || strings.Count(ref, "/") != 4 {
		return errors.New("invalid checkpoint ref or commit")
	}
	if _, err := r.run(ctx, nil, "check-ref-format", ref); err != nil {
		return err
	}
	names, err := r.run(ctx, nil, "remote")
	if err != nil {
		return err
	}
	for _, name := range strings.Split(names, "\n") {
		if name != "" && name == remote && !strings.HasPrefix(name, "-") {
			return nil
		}
	}
	return errors.New("未配置检查点 Git 远程")
}

func Publish(ctx context.Context, dir, remote, ref, commit string) error {
	r := repository{dir: dir}
	if err := validate(ctx, r, remote, ref, commit); err != nil {
		return err
	}
	// An empty expected value permits creation and an already-identical retry.
	_, err := r.run(ctx, nil, "-c", "remote."+remote+".mirror=false", "push", "--no-follow-tags", "--recurse-submodules=no", "--force-with-lease="+ref+":", remote, commit+":"+ref)
	if err != nil {
		return err
	}
	return fetch(ctx, r, remote, ref, commit)
}

func fetch(ctx context.Context, r repository, remote, ref, commit string) error {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	tempRef := "refs/agentrepo/verify/" + hex.EncodeToString(nonce[:])
	_, err := r.run(ctx, nil, "fetch", "--no-tags", "--no-write-fetch-head", "--recurse-submodules=no", "--refmap=", remote, ref+":"+tempRef)
	if err != nil {
		return err
	}
	defer r.run(context.WithoutCancel(ctx), nil, "update-ref", "-d", tempRef)
	out, err := r.run(ctx, nil, "rev-parse", "--verify", tempRef+"^{commit}")
	if err != nil {
		return err
	}
	if out != commit {
		return errors.New("远程检查点 SHA 与清单不一致")
	}
	return nil
}

func Restore(ctx context.Context, dir, remote, ref, commit, dest string) error {
	r := repository{dir: dir}
	if err := validate(ctx, r, remote, ref, commit); err != nil {
		return err
	}
	if err := fetch(ctx, r, remote, ref, commit); err != nil {
		return err
	}
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		return fmt.Errorf("隔离工作区路径已存在或无法访问: %s", dest)
	}
	_, err := r.run(ctx, nil, "worktree", "add", "--detach", "--", dest, commit)
	return err
}
