package gitmeta

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"agentrepo/internal/model"
)

const probeTimeout = 2 * time.Second

var commitPattern = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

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

func runGit(ctx context.Context, cwd string, args ...string) ([]byte, error) {
	cmdArgs := append([]string{
		"--no-optional-locks",
		"-c", "credential.helper=",
		"-c", "protocol.allow=never",
		"-c", "core.fsmonitor=false",
	}, args...)
	cleanup, gitDir, ok := isolatedGitDir(cwd)
	if ok {
		defer cleanup()
		cmdDir := cwd
		cmdArgs = append([]string{"--git-dir", gitDir, "--work-tree", cwd}, cmdArgs...)
		cmd := exec.CommandContext(ctx, "git", cmdArgs...)
		cmd.Dir = cmdDir
		cmd.Env = gitEnvironment()
		cmd.WaitDelay = 100 * time.Millisecond
		var out boundedOutput
		cmd.Stdout = &out
		return out.data, cmd.Run()
	} else {
		cmdArgs = append([]string{"-C", cwd}, cmdArgs...)
	}
	cmd := exec.CommandContext(ctx, "git", cmdArgs...)
	cmd.Env = gitEnvironment()
	cmd.WaitDelay = 100 * time.Millisecond
	var out boundedOutput
	cmd.Stdout = &out
	// Stderr is discarded: config errors can contain a credential-bearing URL.
	err := cmd.Run()
	return out.data, err
}

// isolatedGitDir gives every Git subprocess a tiny metadata directory whose
// config contains no include directives. Objects are read through alternates,
// while the repository's original config is parsed by this package below.
// This keeps Git from ever opening a repository-local include target.
func isolatedGitDir(cwd string) (func(), string, bool) {
	gitDir, commonDir, _, ok := discoverGit(cwd)
	if !ok {
		return func() {}, "", false
	}
	tmp, err := os.MkdirTemp("", "agentrepo-git-")
	if err != nil {
		return func() {}, "", false
	}
	cleanup := func() { _ = os.RemoveAll(tmp) }
	for _, name := range []string{"HEAD", "index", "packed-refs"} {
		src := filepath.Join(gitDir, name)
		if name == "packed-refs" {
			src = filepath.Join(commonDir, name)
		}
		if data, readErr := os.ReadFile(src); readErr == nil {
			_ = os.WriteFile(filepath.Join(tmp, name), data, 0o600)
		}
	}
	_ = copyGitRefs(filepath.Join(commonDir, "refs"), filepath.Join(tmp, "refs"))
	if err := os.MkdirAll(filepath.Join(tmp, "objects", "info"), 0o700); err != nil {
		cleanup()
		return func() {}, "", false
	}
	objects := filepath.Join(commonDir, "objects")
	_ = os.WriteFile(filepath.Join(tmp, "objects", "info", "alternates"), []byte(objects+"\n"), 0o600)
	config := "[core]\n\trepositoryformatversion = 0\n\tbare = false\n"
	if err := os.WriteFile(filepath.Join(tmp, "config"), []byte(config), 0o600); err != nil {
		cleanup()
		return func() {}, "", false
	}
	return cleanup, tmp, true
}

func copyGitRefs(src, dst string) error {
	return filepath.WalkDir(src, func(path string, entry os.DirEntry, err error) error {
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
func discoverGit(cwd string) (gitDir, commonDir, root string, ok bool) {
	p, err := filepath.Abs(cwd)
	if err != nil {
		return "", "", "", false
	}
	for {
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
		value = strings.TrimSpace(value)
		if strings.HasPrefix(strings.ToLower(section), "include") {
			continue
		}
		full := key
		if section != "" {
			full = section + "." + key
		}
		result.values[full] = append(result.values[full], value)
	}
	return result
}

func ProbeDirectory(parent context.Context, deviceID, cwd string) model.RepoWorkspace {
	w := model.RepoWorkspace{DeviceID: deviceID, CWD: cwd, Project: ProjectFromCWD(cwd), WorktreeRoot: cwd, LocalOnly: true, UpdatedAt: time.Now().UTC()}
	ctx, cancel := context.WithTimeout(parent, probeTimeout)
	defer cancel()
	w.RepoKey = localKey(ctx, deviceID, cwd)
	w.RepoName = filepath.Base(cwd)
	if cwd == "" {
		w.RepoName = "未知工作目录"
		return w
	}
	_, commonDir, root, discovered := discoverGit(cwd)
	info, err := readGit(ctx, cwd, "rev-parse", "--show-toplevel")
	if err != nil || !discovered || info == "" {
		return w
	}
	w.IsGit = true
	w.WorktreeRoot = strings.TrimSpace(info)
	if root != "" {
		w.WorktreeRoot = root
	}
	w.CommonDir = commonDir
	w.RepoKey = localKey(ctx, deviceID, w.CommonDir)
	w.RepoName = filepath.Base(w.WorktreeRoot)
	config := readLocalConfig(cwd)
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
			if key := NormalizeRemoteURL(remote.raw); key != "" {
				w.RepoKey, w.RemoteURL, w.LocalOnly = key, SanitizedRemote(remote.raw), false
				w.RepoName = path.Base(strings.TrimPrefix(key, "git:"))
				break
			}
		}
	}
	head, headErr := readGit(ctx, cwd, "rev-parse", "--verify", "HEAD^{commit}")
	headKnown := headErr == nil && commitPattern.MatchString(head)
	if headKnown {
		w.HeadSHA = head
	}
	w.Clean, w.StatusKnown = probeStatus(ctx, cwd)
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
func probeStatus(ctx context.Context, cwd string) (clean, known bool) {
	if unsafeStatusConfig(readLocalConfigLines(cwd)) {
		return false, false
	}
	worktreeClean, known := probeWorktreeFiles(ctx, cwd)
	if !known {
		return false, false
	}
	if !worktreeClean {
		return false, true
	}
	_, code, err := runGitExit(ctx, cwd, "diff", "--cached", "--quiet", "--ignore-submodules=none", "--no-ext-diff", "--no-textconv", "--")
	if err != nil || (code != 0 && code != 1) {
		return false, false
	}
	if code == 1 {
		return false, true
	}
	untracked, code, err := runGitExit(ctx, cwd, "ls-files", "--others", "--exclude-standard", "--")
	if err != nil || code != 0 {
		return false, false
	}
	return strings.TrimSpace(string(untracked)) == "", true
}

// probeWorktreeFiles reconciles stat-only diff results without refreshing the
// index. Git's diff-files may report a file as modified solely because an
// earlier probe observed a different mtime; hashing only those paths gives the
// same content answer while keeping the index untouched.
func probeWorktreeFiles(ctx context.Context, cwd string) (clean, known bool) {
	_, code, err := runGitExit(ctx, cwd, "diff-files", "--quiet", "--ignore-submodules=none", "--no-ext-diff", "--no-textconv", "--")
	if err != nil || (code != 0 && code != 1) {
		return false, false
	}
	if code == 0 {
		// Git may trust a stale stat entry when a same-size file changes within
		// the filesystem timestamp resolution. Hash indexed paths to keep the
		// answer deterministic without invoking any configured filters.
		return verifyIndexedContent(ctx, cwd)
	}
	summary, code, err := runGitExit(ctx, cwd, "diff-files", "--summary", "--ignore-submodules=none", "--no-ext-diff", "--no-textconv", "--")
	if err != nil || code != 0 {
		return false, false
	}
	if strings.TrimSpace(string(summary)) != "" {
		return false, true
	}
	changed, code, err := runGitExit(ctx, cwd, "diff-files", "--name-only", "-z", "--ignore-submodules=none", "--no-ext-diff", "--no-textconv", "--")
	if err != nil || code != 0 {
		return false, false
	}
	index, code, err := runGitExit(ctx, cwd, "ls-files", "--stage", "-z")
	if err != nil || code != 0 {
		return false, false
	}
	indexObjects := map[string]string{}
	for _, record := range bytesSplitNUL(index) {
		metaEnd := strings.IndexByte(string(record), '\t')
		if metaEnd < 0 {
			return false, false
		}
		fields := strings.Fields(string(record[:metaEnd]))
		if len(fields) < 2 {
			return false, false
		}
		indexObjects[string(record[metaEnd+1:])] = fields[1]
	}
	for _, rawPath := range bytesSplitNUL(changed) {
		pathName := string(rawPath)
		want, ok := indexObjects[pathName]
		if !ok || pathName == "" {
			return false, false
		}
		if lineEndingConversionMayApply(ctx, cwd, pathName) {
			// diff-files detected a stat/content mismatch, but the index stores
			// normalized text. Without running repository filters, the safe
			// answer is unknown rather than declaring a clean CRLF worktree dirty.
			return false, false
		}
		got, code, err := runGitExit(ctx, cwd, "hash-object", "--no-filters", "--", pathName)
		if err != nil || code != 0 || strings.TrimSpace(string(got)) != want {
			return false, true
		}
	}
	return true, true
}

func verifyIndexedContent(ctx context.Context, cwd string) (bool, bool) {
	index, code, err := runGitExit(ctx, cwd, "ls-files", "--stage", "-z")
	if err != nil || code != 0 {
		return false, false
	}
	for _, record := range bytesSplitNUL(index) {
		metaEnd := bytes.IndexByte(record, '\t')
		if metaEnd < 0 {
			return false, false
		}
		fields := strings.Fields(string(record[:metaEnd]))
		if len(fields) < 2 {
			return false, false
		}
		pathName := string(record[metaEnd+1:])
		got, code, err := runGitExit(ctx, cwd, "hash-object", "--no-filters", "--", pathName)
		if err != nil || code != 0 {
			return false, false
		}
		if strings.TrimSpace(string(got)) != fields[1] {
			return false, true
		}
	}
	return true, true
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
func lineEndingConversionMayApply(ctx context.Context, cwd, pathName string) bool {
	values := readLocalConfig(cwd).values["core.autocrlf"]
	if len(values) > 0 && !isFalseGitBool(values[len(values)-1]) {
		return true
	}
	attrs, code, err := runGitExit(ctx, cwd, "check-attr", "--all", "--", pathName)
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
func Enrich(ctx context.Context, deviceID string, items []model.Session) ([]model.Session, []model.RepoWorkspace) {
	paths := map[string]bool{}
	for _, item := range items {
		paths[item.CWD] = true
	}
	dirs := make([]string, 0, len(paths))
	for cwd := range paths {
		dirs = append(dirs, cwd)
	}
	sort.Strings(dirs)
	workspaces := make([]model.RepoWorkspace, len(dirs))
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
	byPath := map[string]model.RepoWorkspace{}
	for _, w := range workspaces {
		byPath[w.CWD] = w
	}
	out := append([]model.Session(nil), items...)
	for i := range out {
		w := byPath[out[i].CWD]
		out[i].DeviceID = deviceID
		out[i].RepoKey = w.RepoKey
		out[i].RepoName = w.RepoName
		out[i].LocalOnly = w.LocalOnly
	}
	return out, workspaces
}
