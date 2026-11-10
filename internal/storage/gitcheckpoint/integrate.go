package gitcheckpoint

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/sessions/redact"
)

// Integration records an attempt, not an assertion that the user's current
// working directory is clean. Conflict and refused outcomes permit Agent launch.
type Integration struct {
	Status       string    `json:"status"`
	Message      string    `json:"message"`
	Before       string    `json:"before"`
	BeforeBranch string    `json:"beforeBranch,omitempty"`
	Target       string    `json:"target"`
	Result       string    `json:"result,omitempty"`
	Conflicts    []string  `json:"conflicts,omitempty"`
	At           time.Time `json:"at"`
	Directory    string    `json:"directory"`
	Fingerprint  string    `json:"fingerprint,omitempty"`
	Index        []byte    `json:"index,omitempty"`
	StagedPatch  string    `json:"stagedPatch,omitempty"`
	WorkingPatch string    `json:"workingPatch,omitempty"`
	OwnMerge     bool      `json:"ownMerge,omitempty"`
}

func integrationSave(file string, result Integration) error {
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		return err
	}
	data, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return atomicfile.Write(file, data)
}

func mergeHead(ctx context.Context, r repository) string {
	v, _ := r.run(ctx, nil, "rev-parse", "--verify", "MERGE_HEAD")
	return strings.TrimSpace(v)
}

// directoryFingerprint includes index stages and tracked/untracked work bytes.
// It protects an explicit abort against changes made after this attempt.
func directoryFingerprint(ctx context.Context, r repository) (string, error) {
	names, err := r.run(ctx, nil, "ls-files", "--cached", "--others", "--exclude-standard", "-z")
	if err != nil {
		return "", err
	}
	index, err := r.run(ctx, nil, "ls-files", "--stage", "-z")
	if err != nil {
		return "", err
	}
	head, _ := r.run(ctx, nil, "rev-parse", "--verify", "HEAD")
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00", head, mergeHead(ctx, r), index)
	paths := strings.Split(names, "\x00")
	sort.Strings(paths)
	for _, name := range paths {
		if name == "" {
			continue
		}
		p := filepath.Join(r.dir, filepath.FromSlash(name))
		info, e := os.Lstat(p)
		fmt.Fprintf(h, "%s\x00", name)
		if os.IsNotExist(e) {
			h.Write([]byte("missing\x00"))
			continue
		}
		if e != nil {
			return "", e
		}
		fmt.Fprintf(h, "%s\x00", info.Mode())
		var b []byte
		if info.Mode()&os.ModeSymlink != 0 {
			s, e := os.Readlink(p)
			if e != nil {
				return "", e
			}
			b = []byte(s)
		} else if info.Mode().IsRegular() {
			b, e = os.ReadFile(p)
			if e != nil {
				return "", e
			}
		}
		sum := sha256.Sum256(b)
		h.Write(sum[:])
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Integrate never replays a journaled merge. Git decides whether local changes
// permit merging. It neither checks out the incoming tree nor resets user edits.
func Integrate(ctx context.Context, dir, receipt, commit string) (Integration, error) {
	r := repository{dir: dir}
	var out Integration
	if !oid.MatchString(commit) {
		return out, errors.New("无效的来源提交")
	}
	root, err := r.run(ctx, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return out, err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return out, err
	}
	r.dir = root
	if data, e := os.ReadFile(receipt); e == nil {
		if err = json.Unmarshal(data, &out); err != nil {
			return out, err
		}
		if out.Target != commit || out.Directory != root {
			return out, errors.New("代码准备收据与本次请求不匹配")
		}
		if out.Status == "applying" {
			out.Status = "interrupted"
			out.Message = "上次合并结果未确认，已保留现场；可在会话中检查，不重复合并"
			out.OwnMerge = false
			_ = integrationSave(receipt, out)
		}
		return out, nil
	} else if !os.IsNotExist(e) {
		return out, e
	}
	out = Integration{Target: commit, Directory: root, At: time.Now().UTC(), Status: "applying"}
	out.BeforeBranch, _ = r.run(ctx, nil, "symbolic-ref", "--quiet", "HEAD")
	out.Before, err = r.run(ctx, nil, "rev-parse", "--verify", "HEAD")
	if err != nil {
		// An empty backing repository has no commit yet. Git checkout below
		// still protects local and ignored files; existing histories use merge.
		if _, e := r.run(ctx, nil, "symbolic-ref", "HEAD"); e != nil {
			return out, err
		}
		out.Before = ""
	}
	if _, err = r.run(ctx, nil, "cat-file", "-e", commit+"^{commit}"); err != nil {
		return out, err
	}
	key := sha256.Sum256([]byte(receipt))
	// 16 bytes keep the nested ref path under the Windows MAX_PATH limit for a deep
	// temporary repository (a 64-hex component fails with "unable to create directory").
	ref := "refs/agentrepo/integrations/" + hex.EncodeToString(key[:16])
	if out.Before != "" {
		if _, err = r.run(ctx, nil, "update-ref", ref+"/before", out.Before); err != nil {
			return out, err
		}
	}
	if _, err = r.run(ctx, nil, "update-ref", ref+"/source", commit); err != nil {
		return out, err
	}
	idx, err := r.run(ctx, nil, "rev-parse", "--git-path", "index")
	if err != nil {
		return out, err
	}
	if !filepath.IsAbs(idx) {
		idx = filepath.Join(root, idx)
	}
	out.Index, err = os.ReadFile(idx)
	if err != nil && !os.IsNotExist(err) {
		return out, err
	}
	out.StagedPatch, _ = r.run(ctx, nil, "diff", "--cached", "--binary")
	out.WorkingPatch, _ = r.run(ctx, nil, "diff", "--binary")
	priorMerge := mergeHead(ctx, r)
	equalTree := false
	if out.Before != "" {
		beforeTree, err := r.run(ctx, nil, "rev-parse", out.Before+"^{tree}")
		if err != nil {
			return out, err
		}
		sourceTree, err := r.run(ctx, nil, "rev-parse", commit+"^{tree}")
		if err != nil {
			return out, err
		}
		equalTree = beforeTree == sourceTree
	}
	if err = integrationSave(receipt, out); err != nil {
		return out, err
	}
	if priorMerge != "" {
		out.Status = "refused"
		out.Message = "工作区已有未完成的合并，来源代码尚未合入；可在会话中处理"
	} else if equalTree {
		// Content-only bundles intentionally have no source ancestry. Equal
		// committed trees already contain all incoming code; merging their
		// unrelated histories adds nothing and must not touch local edits.
		out.Status, out.Result = "unchanged", out.Before
		out.Message = "工作区已包含该会话的代码"
		if _, err = r.run(ctx, nil, "update-ref", ref+"/result", out.Result); err != nil {
			return out, err
		}
	} else {
		// No editor or terminal prompts. Preserve the user's Git branch and policies.
		args := []string{"merge", "--no-edit", "--no-overwrite-ignore", commit}
		if out.Before == "" {
			args = []string{"checkout", "--detach", "--no-overwrite-ignore", commit}
		}
		cmd := r.command(ctx, args...)
		cmd.Env = append(cmd.Env, "GIT_MERGE_AUTOEDIT=no")
		output, e := cmd.CombinedOutput()
		if e == nil {
			out.Result, err = r.run(ctx, nil, "rev-parse", "HEAD")
			if err != nil {
				return out, err
			}
			out.Status = "merged"
			out.Message = "已自动合并该会话的工作代码"
			if out.Result == out.Before {
				out.Status = "unchanged"
				out.Message = "工作区已包含该会话的代码"
			}
			if _, err = r.run(ctx, nil, "update-ref", ref+"/result", out.Result); err != nil {
				return out, err
			}
		} else {
			out.Status = "refused"
			out.Message = "来源代码尚未合入：" + redact.Text(string(output))
			if len(out.Message) > 4096 {
				out.Message = out.Message[:4096]
			}
			var exit *exec.ExitError
			if errors.As(e, &exit) && exit.ExitCode() == 1 && mergeHead(ctx, r) == commit {
				out.Status = "conflict"
				out.Message = "自动合并存在冲突，可在启动的会话中处理"
				out.OwnMerge = true
				files, err := r.run(ctx, nil, "diff", "--name-only", "--diff-filter=U", "-z")
				if err != nil {
					return out, err
				}
				for _, f := range strings.Split(files, "\x00") {
					if f != "" {
						out.Conflicts = append(out.Conflicts, f)
					}
				}
			}
		}
	}
	out.Fingerprint, err = directoryFingerprint(ctx, r)
	if err != nil {
		return out, err
	}
	if err = integrationSave(receipt, out); err != nil {
		return out, err
	}
	return out, nil
}

func AbortIntegration(ctx context.Context, dir, receipt string) error {
	data, err := os.ReadFile(receipt)
	if err != nil {
		return err
	}
	var out Integration
	if err = json.Unmarshal(data, &out); err != nil {
		return err
	}
	if dir == "" {
		dir = out.Directory
	}
	r := repository{dir: dir}
	root, err := r.run(ctx, nil, "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	r.dir = root
	if root != out.Directory {
		return errors.New("合并收据与工作区不匹配")
	}
	if mergeHead(ctx, r) != "" && (out.Status == "applying" || out.Status == "interrupted") {
		return errors.New("上次合并结果未确认，无法安全认定冲突归属；已保留现场，请手动核对")
	}
	if !out.OwnMerge || mergeHead(ctx, r) == "" {
		return nil
	}
	if out.Status == "aborting" {
		return errors.New("上次撤销结果未确认，已保留现场，请手动核对")
	}
	fingerprint, err := directoryFingerprint(ctx, r)
	if err != nil {
		return err
	}
	if mergeHead(ctx, r) != out.Target || fingerprint != out.Fingerprint {
		return errors.New("工作区在合并后已被修改，已保留现场；请自行处理后创建 worktree")
	}
	out.Status = "aborting"
	if err = integrationSave(receipt, out); err != nil {
		return err
	}
	if _, err = r.run(ctx, nil, "merge", "--abort"); err != nil {
		return err
	}
	out.OwnMerge = false
	out.Status = "aborted"
	out.Message = "已撤销本次自动合并"
	return integrationSave(receipt, out)
}

// EnsureWorktree is idempotent only for the exact path and shared repository.
func EnsureWorktree(ctx context.Context, repo, target, commit string) error {
	r := repository{dir: repo}
	if !oid.MatchString(commit) {
		return errors.New("无效的来源提交")
	}
	if _, err := os.Stat(target); err == nil {
		w := repository{dir: target}
		root, e := w.run(ctx, nil, "rev-parse", "--show-toplevel")
		if e != nil {
			return e
		}
		canonical, e := filepath.EvalSymlinks(target)
		if e != nil {
			return e
		}
		root, e = filepath.EvalSymlinks(root)
		if e != nil {
			return e
		}
		if filepath.Clean(root) != filepath.Clean(canonical) {
			return errors.New("目标目录不是独立 worktree 的根目录")
		}
		metadata, e := os.Stat(filepath.Join(target, ".git"))
		if e != nil || metadata.IsDir() {
			return errors.New("目标不是已创建的 linked worktree")
		}
		raw, e := os.ReadFile(target + ".agentrepo-create.json")
		if e != nil {
			return errors.New("目标目录缺少本次 worktree 创建收据")
		}
		var saved Integration
		if e = json.Unmarshal(raw, &saved); e != nil {
			return e
		}
		if saved.Directory != target || saved.Target != commit {
			return errors.New("worktree 创建收据与本次请求不匹配")
		}
		common, e := w.run(ctx, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if e != nil {
			return errors.New("目标目录已存在且不是可复用 worktree")
		}
		expected, e := r.run(ctx, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
		if e != nil {
			return e
		}
		head, e := w.run(ctx, nil, "rev-parse", "HEAD")
		if e != nil {
			return e
		}
		if filepath.Clean(common) != filepath.Clean(expected) || head != commit {
			return errors.New("目标 worktree 与本次创建请求不匹配")
		}
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		return err
	}
	journal := target + ".agentrepo-create.json"
	if _, err := os.Stat(journal); err == nil {
		return errors.New("上次 worktree 创建结果未确认，已保留现场，请核对目标目录")
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := integrationSave(journal, Integration{Directory: target, Target: commit, Status: "applying", At: time.Now().UTC()}); err != nil {
		return err
	}
	_, err := r.run(ctx, nil, "worktree", "add", "--detach", target, commit)
	return err
}
