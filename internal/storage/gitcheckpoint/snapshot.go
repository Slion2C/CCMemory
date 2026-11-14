// Package gitcheckpoint captures Git content using a disposable index.
package gitcheckpoint

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"agentrepo/internal/platform/pathidentity"
)

type Snapshot struct {
	Bytes    int64
	Head     string
	Tree     string
	Commit   string
	Included []string
	Excluded []string
}

type repository struct{ dir, index string }

func (r repository) run(ctx context.Context, input []byte, args ...string) (string, error) {
	cmd := r.command(ctx, args...)
	cmd.Env = append(cmd.Env, "GIT_OPTIONAL_LOCKS=0")
	cmd.Stdin = bytes.NewReader(input)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		// Remote and filter diagnostics may contain credential-bearing URLs.
		if strings.Contains(strings.ToLower(stderr.String()), "git-lfs") {
			return "", fmt.Errorf("检查点暂不支持 Git LFS: %w", err)
		}
		return "", gitFailure(args, stderr.String(), err)
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

// command enables long paths for every local operation, including child merge
// processes, without writing configuration or overriding other Git policies.
func (r repository) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", longPathsOption}, args...)...)
	cmd.Dir = r.dir
	for _, env := range os.Environ() {
		key, _, _ := strings.Cut(strings.ToUpper(env), "=")
		switch key {
		case "GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NAMESPACE":
			continue
		}
		cmd.Env = append(cmd.Env, env)
	}
	cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0")
	if r.index != "" {
		cmd.Env = append(cmd.Env, "GIT_INDEX_FILE="+r.index)
	}
	return cmd
}

// gitFailure names the git subcommand (not the "-c" option) and appends the
// stderr that git printed, so a rejected push is visible in the Runner log.
func gitFailure(args []string, stderr string, err error) error {
	return fmt.Errorf("git %s: %w%s", subcommand(args), err, diagnostic(stderr))
}

// subcommand returns the first argument that is not a global option such as
// "-c name=value" or "--no-pager".
func subcommand(args []string) string {
	for i := 0; i < len(args); i++ {
		if args[i] == "-c" {
			i++
			continue
		}
		if !strings.HasPrefix(args[i], "-") {
			return args[i]
		}
	}
	return "?"
}

var (
	// Order matters: query strings are removed before userinfo so an "@" inside a token cannot leak.
	urlQuery = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://[^\s'"?#]*)\?[^\s'"#]*`)
	// Userinfo may contain "@" or "/" inside a password, so the match runs to the last "@" in the token.
	urlUserinfo  = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^\s'"]*@`)
	authHeader   = regexp.MustCompile(`(?i)\b(authorization|proxy-authorization|cookie|set-cookie|x-access-token)\s*[:=][^\r\n]*`)
	secretParam  = regexp.MustCompile(`(?i)\b(password|passwd|pwd|token|secret|access_token|api[_-]?key|sig)=[^\s&'"]*`)
	tokenLiteral = regexp.MustCompile(`gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|glpat-[A-Za-z0-9_-]{20,}|xox[abprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16}`)
)

// redactDiagnostic removes credentials that git may echo: URL query strings,
// userinfo, auth headers, secret-named key=value pairs, and well-known token formats.
func redactDiagnostic(stderr string) string {
	text := urlQuery.ReplaceAllString(stderr, "${1}?REDACTED")
	text = urlUserinfo.ReplaceAllString(text, "${1}REDACTED@")
	text = authHeader.ReplaceAllString(text, "${1}: REDACTED")
	text = secretParam.ReplaceAllString(text, "${1}=REDACTED")
	return tokenLiteral.ReplaceAllString(text, "REDACTED")
}

// diagnostic returns a bounded, single-line stderr excerpt with credentials removed.
func diagnostic(stderr string) string {
	const maxLines = 8
	var lines []string
	for _, line := range strings.Split(redactDiagnostic(stderr), "\n") {
		line = strings.Join(strings.Fields(line), " ")
		if line == "" {
			continue
		}
		if len(lines) == maxLines {
			lines = append(lines, "...")
			break
		}
		lines = append(lines, boundLine(line))
	}
	if len(lines) == 0 {
		return ""
	}
	return ": " + strings.Join(lines, "; ")
}

// boundLine keeps a line's start for context and its end for the cause. Git puts
// the reason ("Filename too long") after long ref and path names.
func boundLine(line string) string {
	const head, tail = 120, 240
	if runes := []rune(line); len(runes) > head+tail {
		return string(runes[:head]) + " ... " + string(runes[len(runes)-tail:])
	}
	return line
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
	index, err := r.run(ctx, nil, "ls-files", "--stage", "-z")
	if err != nil {
		return Snapshot{}, err
	}
	temp, err := os.MkdirTemp("", "agentrepo-index-")
	if err != nil {
		return Snapshot{}, err
	}
	defer os.RemoveAll(temp)

	flags, err := r.run(ctx, nil, "ls-files", "-v", "-z")
	if err != nil {
		return Snapshot{}, err
	}
	for _, entry := range strings.Split(flags, "\x00") {
		// Unmerged stages are flattened only in our disposable index below.
		// Capture actual conflict-file contents without resolving the real index.
		if len(entry) > 1 && entry[0] != 'H' && entry[0] != 'M' {
			return Snapshot{}, fmt.Errorf("Git 特殊索引状态需要先处理：%s", entry)
		}
	}
	r.index = filepath.Join(temp, "index")
	if _, err := r.run(ctx, []byte(index), "update-index", "-z", "--index-info"); err != nil {
		return Snapshot{}, err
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
	headTree, err := r.run(ctx, nil, "rev-parse", head+"^{tree}")
	if err != nil {
		return Snapshot{}, err
	}
	// A restored workspace already points at its saved code snapshot. Reuse it
	// when Git's normalized files are unchanged, rather than growing a chain of
	// empty commits on every stop/save. Keep ancestry for actual edits so later
	// workspace integration can still perform a three-way merge.
	commit := head
	if tree != headTree {
		body := fmt.Sprintf("tree %s\nparent %s\nauthor AgentRepo <checkpoint@agentrepo.local> 1 +0000\ncommitter AgentRepo <checkpoint@agentrepo.local> 1 +0000\n\nAgentRepo workspace checkpoint\n", tree, head)
		commit, err = r.run(ctx, []byte(body), "hash-object", "-w", "-t", "commit", "--stdin")
		if err != nil {
			return Snapshot{}, err
		}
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
	sizes, err := r.run(ctx, nil, "ls-tree", "-r", "--format=%(objectsize)", tree)
	if err != nil {
		return Snapshot{}, err
	}
	var total int64
	if sizes != "" {
		for _, size := range strings.Split(sizes, "\n") {
			n, err := strconv.ParseInt(size, 10, 64)
			if err != nil {
				return Snapshot{}, err
			}
			total += n
		}
	}
	return Snapshot{Head: head, Tree: tree, Commit: commit, Included: included, Excluded: excluded, Bytes: total}, nil
}

// HasRemote distinguishes a local-only code bundle from a Git-backed handoff.
func HasRemote(ctx context.Context, dir string) bool {
	names, err := (repository{dir: dir}).run(ctx, nil, "remote")
	return err != nil || names != "" // Let capture report any Git error.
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

func Pin(ctx context.Context, dir, manifest, commit string) error {
	if len(manifest) != 64 || !oid.MatchString(manifest) || !oid.MatchString(commit) {
		return errors.New("无效的本地检查点")
	}
	_, err := (repository{dir: dir}).run(ctx, nil, "update-ref", "refs/agentrepo/pending/"+manifest, commit)
	return err
}
func ReleasePin(ctx context.Context, dir, manifest, commit string) error {
	if len(manifest) != 64 || !oid.MatchString(manifest) || !oid.MatchString(commit) {
		return errors.New("无效的本地检查点")
	}
	_, err := (repository{dir: dir}).run(ctx, nil, "update-ref", "-d", "refs/agentrepo/pending/"+manifest, commit)
	if err != nil {
		// An ACK or its local receipt can be replayed after successful release.
		_, probeErr := (repository{dir: dir}).run(ctx, nil, "show-ref", "--verify", "--quiet", "refs/agentrepo/pending/"+manifest)
		var code *exec.ExitError
		if errors.As(probeErr, &code) && code.ExitCode() == 1 {
			return nil
		}
	}
	return err
}
func Publish(ctx context.Context, dir, remote, ref, commit string) error {
	r := repository{dir: dir}
	if err := validate(ctx, r, remote, ref, commit); err != nil {
		return err
	}
	// An empty expected value permits creation and an already-identical retry.
	args := remoteCommand(ctx, r, remote, "receive-pack", "push", "--no-follow-tags", "--recurse-submodules=no", "--force-with-lease="+ref+":", remote, commit+":"+ref)
	_, err := r.run(ctx, nil, args...)
	if err != nil {
		return err
	}
	return fetch(ctx, r, remote, ref, commit)
}

// longPathsOption lets git open ref paths longer than the Windows MAX_PATH limit.
// Git ignores it elsewhere. It applies only to the commands that receive it, so no
// repository config is written.
const longPathsOption = "core.longpaths=true"

// remoteCommand builds the arguments for sub (push, fetch, or ls-remote) against remote.
// The ref lock on a bare remote is created by its helper process (receive-pack or
// upload-pack), so for a local path the option is repeated on that helper's command
// line, after the subcommand. A client "-c" alone does not reach the helper.
// Network remotes keep Git's default helper, because a remote host may restrict
// its commands. File URLs keep their transport, including Git's protocol policy.
func remoteCommand(ctx context.Context, r repository, remote, helper, sub string, args ...string) []string {
	out := []string{"-c", longPathsOption}
	if sub == "push" {
		out = append(out, "-c", "remote."+remote+".mirror=false")
	}
	out = append(out, sub)
	if localRemote(ctx, r, remote, sub == "push") {
		out = append(out, "--"+helper+"=git -c "+longPathsOption+" "+helper)
	}
	return append(out, args...)
}

// localRemote checks the effective URLs for this direction. In particular a
// local fetch URL must never replace the helper used by a network push URL.
func localRemote(ctx context.Context, r repository, remote string, push bool) bool {
	args := []string{"remote", "get-url"}
	if push {
		// Push uses every configured push URL; fetch uses only its first URL.
		args = append(args, "--push", "--all")
	}
	raw, err := r.run(ctx, nil, append(args, remote)...)
	if err != nil || raw == "" {
		return false
	}
	for _, address := range strings.Split(raw, "\n") {
		if !localAddress(r.dir, address) {
			return false
		}
	}
	return true
}

func localAddress(dir, address string) bool {
	path := address
	if strings.Contains(address, "://") {
		u, err := url.Parse(address)
		if err != nil || u.Scheme != "file" || (u.Host != "" && u.Host != "localhost") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return false
		}
		path = filepath.FromSlash(u.Path)
		// Windows file URLs spell drive letters as /C:/path.
		if len(path) >= 3 && (path[0] == '/' || path[0] == '\\') && filepath.VolumeName(path[1:]) != "" {
			path = path[1:]
		}
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func fetch(ctx context.Context, r repository, remote, ref, commit string) error {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	tempRef := "refs/agentrepo/verify/" + hex.EncodeToString(nonce[:])
	args := remoteCommand(ctx, r, remote, "upload-pack", "fetch", "--no-tags", "--no-write-fetch-head", "--recurse-submodules=no", "--refmap=", remote, ref+":"+tempRef)
	_, err := r.run(ctx, nil, args...)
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

func Discard(ctx context.Context, dir, remote, ref, commit string) error {
	r := repository{dir: dir}
	if err := validate(ctx, r, remote, ref, commit); err != nil {
		return err
	}
	push, err := r.run(ctx, nil, "remote", "get-url", "--all", "--push", remote)
	if err != nil {
		return err
	}
	fetch, err := r.run(ctx, nil, "remote", "get-url", remote)
	if err != nil || push != fetch {
		return errors.New("清理要求唯一且一致的推送和拉取地址")
	}
	out, err := r.run(ctx, nil, remoteCommand(ctx, r, remote, "upload-pack", "ls-remote", "--refs", remote, ref)...)
	if err != nil {
		return err
	}
	if out == "" {
		return nil
	}
	if out != commit+"\t"+ref {
		return errors.New("检查点引用已改变，拒绝删除")
	}
	args := remoteCommand(ctx, r, remote, "receive-pack", "push", "--no-follow-tags", "--recurse-submodules=no", "--force-with-lease="+ref+":"+commit, remote, ":"+ref)
	_, err = r.run(ctx, nil, args...)
	return err
}
func Verify(ctx context.Context, dir, remote, ref, commit string) error {
	r := repository{dir: dir}
	if err := validate(ctx, r, remote, ref, commit); err != nil {
		return err
	}
	return fetch(ctx, r, remote, ref, commit)
}
func Restore(ctx context.Context, dir, remote, ref, commit, dest string) error {
	r := repository{dir: dir}
	if err := validate(ctx, r, remote, ref, commit); err != nil {
		return err
	}
	if err := fetch(ctx, r, remote, ref, commit); err != nil {
		return err
	}
	info, err := os.Lstat(dest)
	if os.IsNotExist(err) {
		if _, err = r.run(ctx, nil, "worktree", "add", "--detach", "--", dest, commit); err != nil {
			return err
		}
	} else if err != nil || !info.IsDir() {
		return fmt.Errorf("隔离目录无法访问: %s", dest)
	}
	return verifyCheckout(ctx, r, dest, commit)
}

func CheckClean(ctx context.Context, repo, dest, commit string) error {
	return verifyCheckout(ctx, repository{dir: repo}, dest, commit)
}

func Remove(ctx context.Context, repo, dest, commit string, discard bool) error {
	if _, err := os.Lstat(dest); os.IsNotExist(err) {
		return nil
	}
	r := repository{dir: repo}
	args := []string{"worktree", "remove"}
	if discard {
		// Confirm this is still a linked worktree before an explicit discard.
		root, err := (repository{dir: dest}).run(ctx, nil, "rev-parse", "--show-toplevel")
		if err != nil || !pathidentity.SameExisting(root, dest) {
			return errors.New("隔离目录登记不符")
		}
		args = append(args, "--force")
	} else if err := verifyCheckout(ctx, r, dest, commit); err != nil {
		return err
	}
	_, err := r.run(ctx, nil, append(args, "--", dest)...)
	return err
}

// RemoveSaved handles a detached worktree whose changes have since reached READY.
func RemoveSaved(ctx context.Context, repo, dest, original, saved string) error {
	if _, err := os.Lstat(dest); os.IsNotExist(err) {
		return nil
	}
	if err := Remove(ctx, repo, dest, saved, false); err == nil {
		return nil
	}
	w := repository{dir: dest}
	if err := verifyRegistration(ctx, repository{dir: repo}, w, original); err != nil {
		return err
	}
	snap, err := Capture(ctx, dest)
	if err != nil || snap.Commit != saved || len(snap.Excluded) != 0 {
		return errors.New("隔离工作区含有检查点未保存的内容")
	}
	// Preserve any intermediate version kept only in the real index.
	if _, err = w.run(ctx, nil, "diff", "--cached", "--quiet", "HEAD"); err != nil {
		return errors.New("隔离工作区含有独立的暂存修改")
	}
	// Move only the isolated HEAD and index. Keep all working bytes and let
	// ordinary worktree removal detect edits made after this comparison.
	if _, err = w.run(ctx, nil, "reset", "--mixed", "--no-refresh", saved); err != nil {
		return err
	}
	return Remove(ctx, repo, dest, saved, false)
}

func verifyRegistration(ctx context.Context, repo, w repository, commit string) error {
	dest := w.dir
	// Both a registered linked worktree and its exact top-level path are required on retries.
	common, err := repo.run(ctx, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return err
	}
	actual, err := w.run(ctx, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil || !pathidentity.SameExisting(actual, common) {
		return errors.New("隔离目录不属于目标仓库")
	}
	list, err := repo.run(ctx, nil, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return err
	}
	found := false
	for _, field := range strings.Split(list, "\x00") {
		if path, ok := strings.CutPrefix(field, "worktree "); ok && pathidentity.SameExisting(path, dest) {
			found = true
		}
	}
	if !found {
		return errors.New("隔离目录未登记")
	}
	head, err := w.run(ctx, nil, "rev-parse", "--verify", "HEAD")
	if err != nil || head != commit {
		return errors.New("隔离目录的 HEAD 与检查点不符")
	}
	if branch, err := w.run(ctx, nil, "rev-parse", "--abbrev-ref", "HEAD"); err != nil || branch != "HEAD" {
		return errors.New("隔离目录必须为分离 HEAD")
	}
	return nil
}

func verifyCheckout(ctx context.Context, repo repository, dest, commit string) error {
	w := repository{dir: dest}
	if err := verifyRegistration(ctx, repo, w, commit); err != nil {
		return err
	}
	status, err := w.run(ctx, nil, "status", "--porcelain", "--untracked-files=all", "--ignored")
	if err != nil {
		return err
	}
	if status != "" {
		return errors.New("隔离工作区含有未保存的修改，已保留现场")
	}
	// A fresh index rehashes tracked bytes even when stat/assume-unchanged flags mask edits.
	contents, err := Capture(ctx, dest)
	if err != nil {
		return err
	}
	tree, err := w.run(ctx, nil, "rev-parse", commit+"^{tree}")
	if err != nil || contents.Tree != tree {
		return errors.New("隔离目录的文件内容与检查点不符")
	}
	return nil
}
