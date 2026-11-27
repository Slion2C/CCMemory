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
	// LFSUsed records that the snapshot tree carries Git LFS pointers, so the
	// caller must publish the objects before the checkpoint ref and fetch them
	// before a checkout.
	LFSUsed bool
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

// CaptureOptions adjusts one snapshot. The zero value keeps the historical
// behaviour: no Git LFS, no size ceiling, no exclusions.
type CaptureOptions struct {
	// AllowLFS accepts a worktree whose tracked files are Git LFS pointers. The
	// caller must publish and fetch the LFS objects; a snapshot that carries
	// pointers is useless without them.
	AllowLFS bool
	// MaxBlobBytes rejects a snapshot whose largest Git blob exceeds it. Zero
	// disables the check. Code hosts refuse oversized blobs at push time with an
	// opaque error, so the limit is checked before anything is published.
	MaxBlobBytes int64
	// ExcludePaths are worktree-relative, slash-separated paths that must not
	// enter the snapshot. They are stored in the Hub content store instead. A
	// path that is tracked in the real index is still excluded: the caller owns
	// the decision, and a large asset must not enter a Git commit by accident.
	ExcludePaths []string
}

// Capture snapshots dir with the historical options.
func Capture(ctx context.Context, dir string) (Snapshot, error) {
	return CaptureWithOptions(ctx, dir, CaptureOptions{})
}

func CaptureWithOptions(ctx context.Context, dir string, opts CaptureOptions) (Snapshot, error) {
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
	if err := excludeFromIndex(ctx, r, opts.ExcludePaths); err != nil {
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
	lfsUsed := false
	for i := 0; i+2 < len(fields); i += 3 {
		if fields[i+2] != "lfs" {
			continue
		}
		if !opts.AllowLFS {
			return Snapshot{}, fmt.Errorf("检查点暂不支持 Git LFS: %s", fields[i])
		}
		lfsUsed = true
	}
	// A committed pointer whose .gitattributes entry is gone would otherwise slip
	// through the attribute check above.
	pointer, err := hasLFSPointer(ctx, r)
	if err != nil {
		return Snapshot{}, err
	}
	if pointer {
		if !opts.AllowLFS {
			return Snapshot{}, errors.New("检查点暂不支持 Git LFS 指针")
		}
		lfsUsed = true
	}
	if lfsUsed {
		// A snapshot of pointers is useless without the objects, so prove the
		// client exists before anything is committed or pushed.
		if _, err := r.run(ctx, nil, "lfs", "version"); err != nil {
			return Snapshot{}, errors.New("检查点暂不支持 Git LFS：本机未安装 git-lfs")
		}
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
	if len(opts.ExcludePaths) > 0 {
		included = withoutPaths(included, opts.ExcludePaths)
	}
	ignored, err := r.run(ctx, nil, "ls-files", "--others", "--ignored", "--exclude-standard", "--directory", "-z")
	if err != nil {
		return Snapshot{}, err
	}
	var excluded []string
	if ignored != "" {
		excluded = strings.Split(strings.TrimSuffix(ignored, "\x00"), "\x00")
	}
	sizes, err := r.run(ctx, nil, "ls-tree", "-r", "-z", "--format=%(objectsize) %(path)", tree)
	if err != nil {
		return Snapshot{}, err
	}
	var total, largest int64
	var largestPath string
	for _, entry := range strings.Split(strings.TrimSuffix(sizes, "\x00"), "\x00") {
		if entry == "" {
			continue
		}
		rawSize, path, ok := strings.Cut(entry, " ")
		if !ok {
			return Snapshot{}, errors.New("malformed Git tree listing")
		}
		n, err := strconv.ParseInt(rawSize, 10, 64)
		if err != nil {
			return Snapshot{}, err
		}
		total += n
		if n > largest {
			largest, largestPath = n, path
		}
	}
	// A code host refuses an oversized blob at push time with an opaque error.
	// Name the file and the three real ways out before anything is published.
	if opts.MaxBlobBytes > 0 && largest > opts.MaxBlobBytes {
		return Snapshot{}, fmt.Errorf("代码工作区单文件超过 Git 远端上限（%d MiB）：%s。请将其加入 .gitignore、改用 Git LFS，或通过 .agentrepo/supplements.json 托管到 Hub", opts.MaxBlobBytes>>20, largestPath)
	}
	return Snapshot{Head: head, Tree: tree, Commit: commit, Included: included, Excluded: excluded, Bytes: total, LFSUsed: lfsUsed}, nil
}

// excludeFromIndex removes declared supplement paths from the disposable index.
// It never touches the worktree, the real index or the commit: a supplement is
// stored in the Hub content store, not in Git.
func excludeFromIndex(ctx context.Context, r repository, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	var spec strings.Builder
	for _, path := range paths {
		if path == "" || strings.HasPrefix(path, "/") || strings.ContainsAny(path, "\x00\\") || !filepath.IsLocal(filepath.FromSlash(path)) {
			return fmt.Errorf("工作区补充包路径无效: %s", path)
		}
		spec.WriteString(path)
		spec.WriteByte(0)
	}
	// -f keeps the removal index-only even when the staged blob differs from
	// HEAD; the disposable index is ours, and the worktree is never touched.
	// git rm has no -z: the NUL form comes from --pathspec-file-nul.
	_, err := r.run(ctx, []byte(spec.String()), "rm", "--cached", "-f", "--ignore-unmatch", "--quiet", "--pathspec-from-file=-", "--pathspec-file-nul")
	return err
}

// withoutPaths drops excluded entries from an inclusion report.
func withoutPaths(paths, remove []string) []string {
	drop := make(map[string]bool, len(remove))
	for _, path := range remove {
		drop[path] = true
	}
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		if path != "" && !drop[path] {
			out = append(out, path)
		}
	}
	return out
}

// hasLFSPointer reports whether the staged tree already carries LFS pointer
// bytes. That catches a pointer whose .gitattributes entry was removed.
func hasLFSPointer(ctx context.Context, r repository) (bool, error) {
	_, err := r.run(ctx, nil, "grep", "--cached", "-I", "-q", "-e", "^"+lfsPointerHeader+"$", "--", ".")
	if err == nil {
		return true, nil
	}
	var status *exec.ExitError
	if errors.As(err, &status) && status.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

// Tracked reports which of the given worktree-relative paths are in the Git
// index. A Hub-stored supplement must never overwrite one: the commit already
// defines that file, and silently replacing it would make the restore lie.
func Tracked(ctx context.Context, dir string, rels []string) (map[string]bool, error) {
	out := make(map[string]bool, len(rels))
	if len(rels) == 0 {
		return out, nil
	}
	args := []string{"ls-files", "--cached", "-z", "--"}
	for _, rel := range rels {
		if rel == "" || strings.ContainsAny(rel, "\x00") {
			return nil, fmt.Errorf("工作区路径无效: %s", rel)
		}
		args = append(args, rel)
	}
	raw, err := (repository{dir: dir}).run(ctx, nil, args...)
	if err != nil {
		return nil, err
	}
	for _, entry := range strings.Split(strings.TrimSuffix(raw, "\x00"), "\x00") {
		if entry != "" {
			out[entry] = true
		}
	}
	return out, nil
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
