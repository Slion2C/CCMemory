package gitmeta

import (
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
// No credential helper or network command is used; includes are disabled for
// config reads, and fsmonitor is disabled to prevent status launching helpers.
func gitEnvironment() []string {
	var env []string
	for _, e := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(e), "GIT_") {
			env = append(env, e)
		}
	}
	return append(env, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_SYSTEM="+os.DevNull, "GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=core.fsmonitor", "GIT_CONFIG_VALUE_0=false")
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
	cmd := exec.CommandContext(ctx, "git", append([]string{"--no-optional-locks", "-C", cwd}, args...)...)
	cmd.Env = gitEnvironment()
	cmd.WaitDelay = 100 * time.Millisecond
	var out boundedOutput
	cmd.Stdout = &out
	// Stderr is discarded: config errors can contain a credential-bearing URL.
	err := cmd.Run()
	return strings.TrimSpace(string(out.data)), err
}

func ProbeDirectory(parent context.Context, deviceID, cwd string) model.RepoWorkspace {
	w := model.RepoWorkspace{DeviceID: deviceID, CWD: cwd, Project: cwd, WorktreeRoot: cwd, LocalOnly: true, UpdatedAt: time.Now().UTC()}
	w.RepoKey = localKey(deviceID, cwd)
	w.RepoName = filepath.Base(cwd)
	if cwd == "" {
		w.RepoName = "未知工作目录"
		return w
	}
	ctx, cancel := context.WithTimeout(parent, probeTimeout)
	defer cancel()
	info, err := readGit(ctx, cwd, "rev-parse", "--path-format=absolute", "--show-toplevel", "--git-common-dir")
	parts := strings.Split(info, "\n")
	if err != nil || len(parts) != 2 {
		return w
	}
	w.IsGit = true
	w.WorktreeRoot = strings.TrimSpace(parts[0])
	w.CommonDir = strings.TrimSpace(parts[1])
	w.RepoKey = localKey(deviceID, w.CommonDir)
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
	if head, err := readGit(ctx, cwd, "rev-parse", "--verify", "HEAD^{commit}"); err == nil && commitPattern.MatchString(head) {
		w.HeadSHA = head
	}
	if status, err := readGit(ctx, cwd, "status", "--porcelain=v1", "--untracked-files=normal", "--ignore-submodules=none"); err == nil {
		w.Clean = status == ""
		w.StatusKnown = true
	}
	return w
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
