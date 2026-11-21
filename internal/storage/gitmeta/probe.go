package gitmeta

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"agentrepo/internal/sessions"
)

// probeTimeout bounds one ProbeDirectory call. Creating an isolated metadata
// directory, copying refs and running several serial git.exe processes is slow
// under Windows concurrency, so the bound is deliberately generous. It is a
// variable only so tests can shrink it to exercise the deadline path.
var probeTimeout = 5 * time.Second

var (
	errNoGitRepository = errors.New("not a Git repository")
	errGitIsolation    = errors.New("Git metadata isolation failed")
)

// gitEnvironment ignores inherited Git overrides and global/system config.
// Probes must never fetch missing objects or consult credentials. Every
// command also supplies the critical -c overrides in readGit, because local
// repository config is otherwise allowed to override these environment knobs.
func gitEnvironment() []string {
	var env []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(e), "GIT_") {
			env = append(env, e)
		}
	}
	return append(env,
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ASKPASS=",
		"GIT_ASKPASS_REQUIRE=0",
		"GIT_PROTOCOL_FROM_USER=0",
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_SYSTEM="+os.DevNull,
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_COUNT=3",
		"GIT_CONFIG_KEY_0=credential.helper", "GIT_CONFIG_VALUE_0=",
		"GIT_CONFIG_KEY_1=protocol.allow", "GIT_CONFIG_VALUE_1=never",
		"GIT_CONFIG_KEY_2=core.fsmonitor", "GIT_CONFIG_VALUE_2=false",
	)
}

type boundedOutput struct{ data []byte }

func (b *boundedOutput) Write(p []byte) (int, error) {
	if len(b.data)+len(p) > 64<<10 {
		return 0, errors.New("git output limit")
	}
	b.data = append(b.data, p...)
	return len(p), nil
}

func readGit(ctx context.Context, cwd string, args ...string) (string, error) {
	data, err := runGit(ctx, cwd, args...)
	return strings.TrimSpace(string(data)), err
}

type gitSnapshot struct {
	cleanup func()
	gitDir  string
	root    string
}

func newGitSnapshot(ctx context.Context, cwd string) (*gitSnapshot, error) {
	cleanup, gitDir, root, err := isolatedGitDir(ctx, cwd)
	if err != nil {
		return nil, err
	}
	return &gitSnapshot{cleanup: cleanup, gitDir: gitDir, root: root}, nil
}

func (s *gitSnapshot) close() {
	if s != nil && s.cleanup != nil {
		s.cleanup()
	}
}

func (s *gitSnapshot) run(ctx context.Context, args ...string) ([]byte, error) {
	if s == nil {
		return nil, errGitIsolation
	}
	cmdArgs := append([]string{
		"--no-optional-locks",
		"-c", "credential.helper=",
		"-c", "protocol.allow=never",
		"-c", "core.fsmonitor=false",
	}, args...)
	cmdArgs = append([]string{"--git-dir", s.gitDir, "--work-tree", s.root}, cmdArgs...)
	cmd := exec.CommandContext(ctx, "git", cmdArgs...)
	cmd.Dir = s.root
	cmd.Env = gitEnvironment()
	cmd.WaitDelay = 100 * time.Millisecond
	var out boundedOutput
	cmd.Stdout = &out
	return out.data, cmd.Run()
}

func runGit(ctx context.Context, cwd string, args ...string) ([]byte, error) {
	snapshot, err := newGitSnapshot(ctx, cwd)
	if err != nil {
		return nil, err
	}
	defer snapshot.close()
	return snapshot.run(ctx, args...)
}

// isolatedGitDir gives every Git subprocess a tiny metadata directory whose
// config contains no include directives. Objects are read through alternates,
// while the repository's original config is parsed by this package below.
// This keeps Git from ever opening a repository-local include target.
func isolatedGitDir(ctx context.Context, cwd string) (func(), string, string, error) {
	gitDir, commonDir, root, ok := discoverGitContext(ctx, cwd)
	if !ok {
		if ctx.Err() != nil {
			return func() {}, "", "", ctx.Err()
		}
		return func() {}, "", "", errNoGitRepository
	}
	tmp, err := os.MkdirTemp("", "agentrepo-git-")
	if err != nil {
		return func() {}, "", "", fmt.Errorf("%w: create temp dir: %v", errGitIsolation, err)
	}
	cleanup := func() { _ = os.RemoveAll(tmp) }
	if err := ctx.Err(); err != nil {
		cleanup()
		return func() {}, "", "", err
	}
	for _, name := range []string{"HEAD", "index", "packed-refs"} {
		if err := ctx.Err(); err != nil {
			cleanup()
			return func() {}, "", "", err
		}
		src := filepath.Join(gitDir, name)
		if name == "packed-refs" {
			src = filepath.Join(commonDir, name)
		}
		data, readErr := os.ReadFile(src)
		if readErr != nil {
			if os.IsNotExist(readErr) {
				continue
			}
			cleanup()
			return func() {}, "", "", fmt.Errorf("%w: read %s: %v", errGitIsolation, name, readErr)
		}
		if err := os.WriteFile(filepath.Join(tmp, name), data, 0o600); err != nil {
			cleanup()
			return func() {}, "", "", fmt.Errorf("%w: copy %s: %v", errGitIsolation, name, err)
		}
	}
	if err := copyGitRefs(ctx, filepath.Join(commonDir, "refs"), filepath.Join(tmp, "refs")); err != nil {
		cleanup()
		return func() {}, "", "", fmt.Errorf("%w: copy refs: %v", errGitIsolation, err)
	}
	if err := os.MkdirAll(filepath.Join(tmp, "objects", "info"), 0o700); err != nil {
		cleanup()
		return func() {}, "", "", fmt.Errorf("%w: create objects: %v", errGitIsolation, err)
	}
	objects := filepath.Join(commonDir, "objects")
	if err := os.WriteFile(filepath.Join(tmp, "objects", "info", "alternates"), []byte(objects+"\n"), 0o600); err != nil {
		cleanup()
		return func() {}, "", "", fmt.Errorf("%w: write alternates: %v", errGitIsolation, err)
	}
	if err := ctx.Err(); err != nil {
		cleanup()
		return func() {}, "", "", err
	}
	configData, err := os.ReadFile(filepath.Join(commonDir, "config"))
	if err != nil {
		cleanup()
		return func() {}, "", "", fmt.Errorf("%w: read config: %v", errGitIsolation, err)
	}
	if err := ctx.Err(); err != nil {
		cleanup()
		return func() {}, "", "", err
	}
	local := parseLocalConfig(configData)
	formatVersion := "0"
	if values, present := local.values["core.repositoryformatversion"]; present {
		if !validIsolatedConfigValues(values, "0", "1") {
			cleanup()
			return func() {}, "", "", fmt.Errorf("%w: invalid core.repositoryformatversion", errGitIsolation)
		}
		formatVersion = values[len(values)-1]
	}
	config := "[core]\n\trepositoryformatversion = " + formatVersion + "\n\tbare = false\n"
	if values, present := local.values["extensions.objectformat"]; present {
		if !validIsolatedConfigValues(values, "sha1", "sha256") {
			cleanup()
			return func() {}, "", "", fmt.Errorf("%w: invalid extensions.objectFormat", errGitIsolation)
		}
		config += "[extensions]\n\tobjectformat = " + values[len(values)-1] + "\n"
	}
	if err := os.WriteFile(filepath.Join(tmp, "config"), []byte(config), 0o600); err != nil {
		cleanup()
		return func() {}, "", "", fmt.Errorf("%w: write config: %v", errGitIsolation, err)
	}
	return cleanup, tmp, root, nil
}

func validIsolatedConfigValues(values []string, allowed ...string) bool {
	if len(values) == 0 {
		return false
	}
	valid := make(map[string]struct{}, len(allowed))
	for _, value := range allowed {
		valid[value] = struct{}{}
	}
	for _, value := range values {
		if value == "" || strings.ContainsAny(value, "\r\n[]") || strings.IndexFunc(value, unicode.IsControl) >= 0 {
			return false
		}
		if _, ok := valid[value]; !ok {
			return false
		}
	}
	return true
}

func copyGitRefs(ctx context.Context, src, dst string) error {
	if _, err := os.Stat(src); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return filepath.WalkDir(src, func(path string, entry os.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		out := filepath.Join(dst, rel)
		if entry.IsDir() {
			return os.MkdirAll(out, 0o700)
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(out, data, 0o600)
	})
}

// runGitExit is used for read-only commands where exit code 1 is a meaningful
// result (for example, diff --quiet means the worktree is dirty).
func runGitExit(ctx context.Context, cwd string, args ...string) ([]byte, int, error) {
	data, err := runGit(ctx, cwd, args...)
	return gitExitResult(data, err)
}

func readGitSnapshot(ctx context.Context, snapshot *gitSnapshot, args ...string) (string, error) {
	data, err := snapshot.run(ctx, args...)
	return strings.TrimSpace(string(data)), err
}

func runGitExitSnapshot(ctx context.Context, snapshot *gitSnapshot, args ...string) ([]byte, int, error) {
	data, err := snapshot.run(ctx, args...)
	return gitExitResult(data, err)
}

func gitExitResult(data []byte, err error) ([]byte, int, error) {
	if err == nil {
		return data, 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return data, exitErr.ExitCode(), nil
	}
	return data, -1, err
}

// discoverGit follows only the .git pointer and commondir files. It never
// invokes Git, so a repository config include cannot influence discovery.
// HasRepository distinguishes an absent repository from a failed metadata probe.
func HasRepository(ctx context.Context, cwd string) bool {
	_, _, _, ok := discoverGitContext(ctx, cwd)
	return ok
}
func discoverGit(cwd string) (gitDir, commonDir, root string, ok bool) {
	return discoverGitContext(context.Background(), cwd)
}

func discoverGitContext(ctx context.Context, cwd string) (gitDir, commonDir, root string, ok bool) {
	p, err := filepath.Abs(cwd)
	if err != nil {
		return "", "", "", false
	}
	for {
		if ctx.Err() != nil {
			return "", "", "", false
		}
		candidate := filepath.Join(p, ".git")
		info, statErr := os.Stat(candidate)
		if statErr == nil {
			gitDir = candidate
			if !info.IsDir() {
				data, readErr := os.ReadFile(candidate)
				if readErr != nil || !strings.HasPrefix(strings.TrimSpace(string(data)), "gitdir:") {
					return "", "", "", false
				}
				gitDir = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(data)), "gitdir:"))
				if !filepath.IsAbs(gitDir) {
					gitDir = filepath.Join(p, gitDir)
				}
			}
			gitDir, _ = filepath.Abs(gitDir)
			commonDir = gitDir
			if data, readErr := os.ReadFile(filepath.Join(gitDir, "commondir")); readErr == nil {
				value := strings.TrimSpace(string(data))
				if value != "" {
					if !filepath.IsAbs(value) {
						value = filepath.Join(gitDir, value)
					}
					commonDir, _ = filepath.Abs(value)
				}
			}
			return gitDir, commonDir, p, true
		}
		parent := filepath.Dir(p)
		if parent == p {
			break
		}
		p = parent
	}
	return "", "", "", false
}

type localConfig struct {
	section string
	values  map[string][]string
}

func readLocalConfig(cwd string) localConfig {
	_, commonDir, _, ok := discoverGit(cwd)
	if !ok {
		return localConfig{values: map[string][]string{}}
	}
	data, err := os.ReadFile(filepath.Join(commonDir, "config"))
	if err != nil {
		return localConfig{values: map[string][]string{}}
	}
	return parseLocalConfig(data)
}

func parseLocalConfig(data []byte) localConfig {
	result := localConfig{values: map[string][]string{}}
	section := ""
	for _, raw := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			if at := strings.Index(section, ` "`); at > 0 && strings.HasSuffix(section, `"`) {
				section = section[:at] + "." + strings.TrimSuffix(strings.TrimPrefix(section[at+1:], `"`), `"`)
			}
			continue
		}
		key, value, found := strings.Cut(line, "=")
		if !found {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		if strings.HasPrefix(strings.ToLower(section), "include") {
			continue
		}
		value = parseConfigValue(value)
		full := key
		if section != "" {
			full = section + "." + key
		}
		result.values[full] = append(result.values[full], value)
	}
	return result
}

// parseConfigValue implements the small part of Git's config value grammar
// needed for metadata. It removes quotes, decodes common quoted escapes and
// stops at an unquoted trailing # or ; comment.
func parseConfigValue(raw string) string {
	raw = strings.TrimSpace(raw)
	var out strings.Builder
	quoted, escaped := false, false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if escaped {
			switch c {
			case 'n':
				out.WriteByte('\n')
			case 't':
				out.WriteByte('\t')
			case 'b':
				out.WriteByte('\b')
			default:
				out.WriteByte(c)
			}
			escaped = false
			continue
		}
		if quoted && c == '\\' {
			escaped = true
			continue
		}
		if c == '"' {
			quoted = !quoted
			continue
		}
		if !quoted && (c == '#' || c == ';') && (i == 0 || raw[i-1] == ' ' || raw[i-1] == '\t') {
			break
		}
		out.WriteByte(c)
	}
	return strings.TrimSpace(out.String())
}

func ProbeDirectory(parent context.Context, deviceID, cwd string) sessions.RepoWorkspace {
	w := sessions.RepoWorkspace{DeviceID: deviceID, CWD: cwd, Project: sessions.ProjectFromCWD(cwd), WorktreeRoot: cwd, LocalOnly: true, UpdatedAt: time.Now().UTC()}
	ctx, cancel := context.WithTimeout(parent, probeTimeout)
	defer cancel()
	w.RepoKey = localKey(ctx, deviceID, cwd)
	w.RepoName = filepath.Base(cwd)
	if cwd == "" {
		w.RepoName = "未知工作目录"
		return w
	}
	_, commonDir, root, discovered := discoverGitContext(ctx, cwd)
	if !discovered || root == "" {
		return w
	}
	snapshot, err := newGitSnapshot(ctx, root)
	if err != nil {
		return w
	}
	defer snapshot.close()
	info, err := readGitSnapshot(ctx, snapshot, "rev-parse", "--show-toplevel")
	if err != nil || info == "" {
		return w
	}
	w.IsGit = true
	w.WorktreeRoot = root
	w.CommonDir = resolveLocalPath(ctx, commonDir)
	w.RepoKey = sessions.LocalRepoKey(deviceID, w.CommonDir)
	w.RepoName = filepath.Base(w.WorktreeRoot)
	config := readLocalConfig(w.WorktreeRoot)
	{
		type remote struct{ name, raw string }
		var remotes []remote
		for key, values := range config.values {
			if strings.HasPrefix(key, "remote.") && strings.HasSuffix(key, ".url") {
				for _, value := range values {
					remotes = append(remotes, remote{key, value})
				}
			}
		}
		sort.SliceStable(remotes, func(i, j int) bool {
			if remotes[i].name == "remote.origin.url" {
				return remotes[j].name != "remote.origin.url"
			}
			if remotes[j].name == "remote.origin.url" {
				return false
			}
			return remotes[i].name < remotes[j].name
		})
		for _, remote := range remotes {
			if key := sessions.NormalizeRemoteURL(remote.raw); key != "" {
				w.RepoKey, w.RemoteURL, w.LocalOnly = key, sessions.SanitizedRemote(remote.raw), false
				w.RepoName = path.Base(strings.TrimPrefix(key, "git:"))
				break
			}
		}
	}
	head, headErr := readGitSnapshot(ctx, snapshot, "rev-parse", "--verify", "HEAD^{commit}")
	headKnown := headErr == nil && sessions.ValidCommitSHA(head)
	if headKnown {
		w.HeadSHA = head
		if tree, err := readGitSnapshot(ctx, snapshot, "rev-parse", "--verify", head+"^{tree}"); err == nil && sessions.ValidCommitSHA(tree) {
			w.TreeSHA = tree
		}
	}
	w.Clean, w.StatusKnown = probeStatus(ctx, snapshot, w.WorktreeRoot)
	if !headKnown {
		// A repository without a resolvable commit may be empty or may be
		// missing an object. Both cases are insufficient evidence for a clean
		// status, so expose unknown rather than allowing a partial clone to
		// claim cleanliness.
		w.Clean = false
		w.StatusKnown = false
	}
	return w
}

// probeStatus avoids git status entirely. status refreshes the index and may
// execute repository-defined clean/process filters, fsmonitor hooks, or diff
// helpers. The diff/ls-files primitives below are read-only and are run with
// external diff/text conversion disabled. If any configured external helper is
// present, the safe answer is unknown rather than executing it.
func probeStatus(ctx context.Context, snapshot *gitSnapshot, cwd string) (clean, known bool) {
	if unsafeStatusConfig(readLocalConfigLines(cwd)) {
		return false, false
	}
	if initialized, known := hasInitializedSubmodule(ctx, snapshot, cwd); !known || initialized {
		return false, false
	}
	worktreeClean, known := probeWorktreeFiles(ctx, snapshot, cwd)
	if !known {
		return false, false
	}
	if !worktreeClean {
		return false, true
	}
	_, code, err := runGitExitSnapshot(ctx, snapshot, "diff", "--cached", "--quiet", "--ignore-submodules=all", "--no-ext-diff", "--no-textconv", "--")
	if err != nil || (code != 0 && code != 1) {
		return false, false
	}
	if code == 1 {
		return false, true
	}
	untracked, code, err := runGitExitSnapshot(ctx, snapshot, "ls-files", "--others", "--exclude-standard", "--")
	if err != nil || code != 0 {
		return false, false
	}
	return strings.TrimSpace(string(untracked)) == "", true
}

// probeWorktreeFiles reconciles stat-only diff results without refreshing the
// index. Git's diff-files may report a file as modified solely because an
// earlier probe observed a different mtime; hashing only those paths gives the
// same content answer while keeping the index untouched.
func probeWorktreeFiles(ctx context.Context, snapshot *gitSnapshot, cwd string) (clean, known bool) {
	_, code, err := runGitExitSnapshot(ctx, snapshot, "diff-files", "--quiet", "--ignore-submodules=all", "--no-ext-diff", "--no-textconv", "--")
	if err != nil || (code != 0 && code != 1) {
		return false, false
	}
	if code == 0 {
		// A complete byte-for-byte check would need one Git process per path and
		// can itself conflict with Git's line-ending conversion. Trust Git's
		// read-only result unless built-in conversion makes that result unsafe.
		if contentConversionMayApply(cwd) {
			return false, false
		}
		return true, true
	}
	changed, code, err := runGitExitSnapshot(ctx, snapshot, "diff-files", "--name-only", "-z", "--ignore-submodules=all", "--no-ext-diff", "--no-textconv", "--")
	if err != nil || code != 0 {
		return false, false
	}
	paths := bytesSplitNUL(changed)
	if len(paths) == 0 {
		return false, false
	}
	return verifyChangedContent(ctx, snapshot, cwd, paths)
}

func verifyChangedContent(ctx context.Context, snapshot *gitSnapshot, cwd string, paths [][]byte) (clean, known bool) {
	index, code, err := runGitExitSnapshot(ctx, snapshot, "ls-files", "--stage", "-z")
	if err != nil || code != 0 {
		return false, false
	}
	indexObjects := map[string]string{}
	for _, record := range bytesSplitNUL(index) {
		metaEnd := bytes.IndexByte(record, '\t')
		if metaEnd < 0 {
			return false, false
		}
		fields := strings.Fields(string(record[:metaEnd]))
		if len(fields) < 2 {
			return false, false
		}
		indexObjects[string(record[metaEnd+1:])] = fields[1]
	}
	hashArgs := []string{"hash-object", "--no-filters", "--"}
	wants := make([]string, 0, len(paths))
	for _, rawPath := range paths {
		pathName := string(rawPath)
		if pathName == "" {
			return false, false
		}
		if lineEndingConversionMayApply(ctx, snapshot, cwd, pathName) {
			// diff-files detected a stat/content mismatch, but the index stores
			// normalized text. Without running repository filters, the safe
			// answer is unknown rather than declaring a clean CRLF worktree dirty.
			return false, false
		}
		want, ok := indexObjects[pathName]
		if !ok {
			return false, false
		}
		hashArgs = append(hashArgs, pathName)
		wants = append(wants, want)
	}
	got, code, err := runGitExitSnapshot(ctx, snapshot, hashArgs...)
	if err != nil || code != 0 {
		return false, false
	}
	hashes := strings.Fields(string(got))
	if len(hashes) != len(wants) {
		return false, false
	}
	for i := range wants {
		if hashes[i] != wants[i] {
			return false, true
		}
	}
	return true, true
}

func hasInitializedSubmodule(ctx context.Context, snapshot *gitSnapshot, cwd string) (initialized, known bool) {
	data, code, err := runGitExitSnapshot(ctx, snapshot, "ls-files", "--stage", "-z")
	if err != nil || code != 0 {
		return false, false
	}
	for _, record := range bytesSplitNUL(data) {
		metaEnd := bytes.IndexByte(record, '\t')
		if metaEnd < 0 {
			return false, false
		}
		fields := strings.Fields(string(record[:metaEnd]))
		if len(fields) < 1 || fields[0] != "160000" {
			continue
		}
		pathName := string(record[metaEnd+1:])
		if pathName == "" {
			return false, false
		}
		submodule := filepath.Join(cwd, filepath.FromSlash(pathName))
		if _, err := os.Stat(filepath.Join(submodule, ".git")); err == nil {
			return true, true
		} else if !os.IsNotExist(err) {
			return false, false
		}
	}
	return false, true
}

func contentConversionMayApply(cwd string) bool {
	config := readLocalConfig(cwd)
	values := config.values["core.autocrlf"]
	if len(values) > 0 && !isFalseGitBool(values[len(values)-1]) {
		return true
	}
	_, err := os.Stat(filepath.Join(cwd, ".gitattributes"))
	return err == nil
}

func unsafeStatusConfig(config string) bool {
	for _, line := range strings.Split(config, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		if !strings.HasPrefix(key, "filter.") && key != "core.fsmonitor" && !strings.HasPrefix(key, "diff.") {
			continue
		}
		if key == "core.fsmonitor" && isFalseGitBool(value) {
			continue
		}
		return true
	}
	return false
}

func isFalseGitBool(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "false", "0", "no", "off":
		return true
	default:
		return false
	}
}

// lineEndingConversionMayApply checks only built-in Git configuration and
// attributes. It never asks Git to clean a file, so external filters remain
// outside the probe's trust boundary.
func lineEndingConversionMayApply(ctx context.Context, snapshot *gitSnapshot, cwd, pathName string) bool {
	values := readLocalConfig(cwd).values["core.autocrlf"]
	if len(values) > 0 && !isFalseGitBool(values[len(values)-1]) {
		return true
	}
	attrs, code, err := runGitExitSnapshot(ctx, snapshot, "check-attr", "--all", "--", pathName)
	if err != nil || code != 0 {
		return true
	}
	for _, line := range strings.Split(string(attrs), "\n") {
		for _, attr := range []string{"text", "eol"} {
			marker := ": " + attr + ": "
			if at := strings.Index(line, marker); at >= 0 {
				value := strings.TrimSpace(line[at+len(marker):])
				if value != "unspecified" && value != "unset" {
					return true
				}
			}
		}
	}
	return false
}

func readLocalConfigLines(cwd string) string {
	config := readLocalConfig(cwd)
	var lines []string
	for key, values := range config.values {
		for _, value := range values {
			lines = append(lines, key+" "+value)
		}
	}
	return strings.Join(lines, "\n")
}

func bytesSplitNUL(data []byte) [][]byte {
	parts := bytes.Split(data, []byte{0})
	if len(parts) > 0 && len(parts[len(parts)-1]) == 0 {
		parts = parts[:len(parts)-1]
	}
	return parts
}

// Enrich deduplicates working directories and probes at most four at a time.
// It returns new session values, preserving all native file handles locally.
func Enrich(ctx context.Context, deviceID string, items []sessions.Session) ([]sessions.Session, []sessions.RepoWorkspace) {
	paths := map[string]bool{}
	for _, item := range items {
		paths[item.CWD] = true
	}
	dirs := make([]string, 0, len(paths))
	for cwd := range paths {
		dirs = append(dirs, cwd)
	}
	sort.Strings(dirs)
	workspaces := make([]sessions.RepoWorkspace, len(dirs))
	jobs := make(chan int)
	var wg sync.WaitGroup
	for n := 0; n < 4; n++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				workspaces[i] = ProbeDirectory(ctx, deviceID, dirs[i])
			}
		}()
	}
	for i := range dirs {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	byPath := map[string]sessions.RepoWorkspace{}
	for _, w := range workspaces {
		byPath[w.CWD] = w
	}
	out := append([]sessions.Session(nil), items...)
	for i := range out {
		w := byPath[out[i].CWD]
		out[i].DeviceID = deviceID
		out[i].RepoKey = w.RepoKey
		out[i].RepoName = w.RepoName
		out[i].LocalOnly = w.LocalOnly
	}
	return out, workspaces
}
