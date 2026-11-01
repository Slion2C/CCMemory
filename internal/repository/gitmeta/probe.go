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
		"-C", cwd,
	}, args...)
	cmd := exec.CommandContext(ctx, "git", cmdArgs...)
	cmd.Env = gitEnvironment()
	cmd.WaitDelay = 100 * time.Millisecond
	var out boundedOutput
	cmd.Stdout = &out
	// Stderr is discarded: config errors can contain a credential-bearing URL.
	err := cmd.Run()
	return out.data, err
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
	info, err := readGit(ctx, cwd, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-common-dir")
	parts := strings.Split(info, "\n")
	if err != nil || len(parts) != 2 {
		return w
	}
	w.IsGit = true
	w.WorktreeRoot = strings.TrimSpace(parts[0])
	w.CommonDir = strings.TrimSpace(parts[1])
	w.RepoKey = localKey(ctx, deviceID, w.CommonDir)
	w.RepoName = filepath.Base(w.WorktreeRoot)
	config, err := readGit(ctx, cwd, "config", "--local", "--no-includes", "--get-regexp", `^remote\..*\.url$`)
	if err == nil {
		type remote struct{ name, raw string }
		var remotes []remote
		for _, line := range strings.Split(config, "\n") {
			key, value, ok := strings.Cut(line, " ")
			if ok {
				remotes = append(remotes, remote{key, strings.TrimSpace(value)})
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
		if len(remotes) > 0 {
			if key := NormalizeRemoteURL(remotes[0].raw); key != "" {
				w.RepoKey, w.RemoteURL, w.LocalOnly = key, SanitizedRemote(remotes[0].raw), false
				w.RepoName = path.Base(strings.TrimPrefix(key, "git:"))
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
	config, code, err := runGitExit(ctx, cwd, "config", "--local", "--no-includes", "--get-regexp", `^(filter\..+\.(clean|process|smudge|required)|core\.fsmonitor|diff\..+\.(textconv|external))$`)
	if err != nil || (code != 0 && code != 1) {
		return false, false
	}
	if unsafeStatusConfig(string(config)) {
		return false, false
	}
	worktreeClean, known := probeWorktreeFiles(ctx, cwd)
	if !known {
		return false, false
	}
	if !worktreeClean {
		return false, true
	}
	_, code, err = runGitExit(ctx, cwd, "diff", "--cached", "--quiet", "--ignore-submodules=none", "--no-ext-diff", "--no-textconv", "--")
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
		return true, true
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

func unsafeStatusConfig(config string) bool {
	for _, line := range strings.Split(config, "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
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
	value, code, err := runGitExit(ctx, cwd, "config", "--local", "--no-includes", "--get", "core.autocrlf")
	if err != nil || (code != 0 && code != 1) {
		return true
	}
	if code == 0 && !isFalseGitBool(string(value)) {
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
