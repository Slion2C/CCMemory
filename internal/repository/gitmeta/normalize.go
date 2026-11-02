// Package gitmeta reads Git metadata without changing the index or worktree.
package gitmeta

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"net/url"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"agentrepo/internal/model"
)

// parseRemoteURL parses both SCP and URL remote syntax while keeping the
// repository path (including repeated .git suffixes) intact. Identity
// normalization and display sanitization must both use this one parser, but
// only NormalizeRemoteURL removes the one canonical trailing .git suffix.
func parseRemoteURL(raw string) (scheme, host, p string, ok bool) {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "://") {
		// SCP syntax. Reject drive letters, absolute and relative local paths.
		i := strings.Index(raw, ":")
		if i <= 1 || strings.ContainsAny(raw[:i], `/\`) || strings.HasPrefix(raw, ".") {
			return "", "", "", false
		}
		host := raw[:i]
		if at := strings.LastIndex(host, "@"); at >= 0 {
			host = host[at+1:]
		}
		raw = "ssh://" + host + "/" + raw[i+1:]
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", "", false
	}
	scheme = strings.ToLower(u.Scheme)
	switch scheme {
	case "http", "https", "ssh", "git":
	default:
		return "", "", "", false
	}
	host = strings.ToLower(u.Hostname())
	if host == "" || strings.ContainsAny(host, " @\\") {
		return "", "", "", false
	}
	port := u.Port()
	if (scheme == "ssh" && port == "22") || (scheme == "http" && port == "80") || (scheme == "https" && port == "443") || (scheme == "git" && port == "9418") {
		port = ""
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	p = strings.ToLower(strings.Trim(u.Path, "/"))
	p = strings.Trim(path.Clean("/"+p), "/")
	if p == "" || strings.ContainsAny(p, "\\\x00\r\n") {
		return "", "", "", false
	}
	return scheme, host, p, true
}

// NormalizeRemoteURL returns an identity with no userinfo, query or fragment.
// Local/file remotes cannot establish a cross-device identity. Case folding
// of repository paths is a deliberate product rule, including on custom hosts.
func NormalizeRemoteURL(raw string) string {
	_, host, p, ok := parseRemoteURL(raw)
	if !ok {
		return ""
	}
	p = strings.TrimSuffix(p, ".git")
	if p == "" {
		return ""
	}
	// Escape reserved characters so a sanitized identity can itself be parsed
	// without accidentally interpreting path text as credentials or a query.
	p = (&url.URL{Path: p}).EscapedPath()
	return "git:" + host + "/" + p
}

// SanitizedRemote is the canonical display URL. Never persist the raw config.
func SanitizedRemote(raw string) string {
	scheme, host, p, ok := parseRemoteURL(raw)
	if !ok {
		return ""
	}
	p = (&url.URL{Path: p}).EscapedPath()
	return scheme + "://" + host + "/" + p
}

// ProjectFromCWD is the same presentation rule used by the native catalog.
// A runner's Project field is untrusted; the CWD is the only source of truth.
func ProjectFromCWD(cwd string) string {
	if cwd == "" {
		return "未知工作目录"
	}
	return cwd
}

var evalSymlinks = filepath.EvalSymlinks

var localResolve = struct {
	sync.Mutex
	inFlight map[string]struct{}
	sem      chan struct{}
}{inFlight: map[string]struct{}{}, sem: make(chan struct{}, 4)}

// canonicalLocalPath is shared by Runner and Hub. A Hub may receive a
// Windows path while running on Linux, so filepath.Clean alone is not enough.
// Drive and UNC paths use Windows' case-insensitive comparison rules; POSIX
// paths retain their case.
func canonicalLocalPath(directory string) string {
	raw := strings.ReplaceAll(directory, `\`, "/")
	windowsStyle := runtime.GOOS == "windows" || isWindowsPath(raw)
	p := path.Clean(raw)
	if windowsStyle {
		p = strings.ToLower(p)
	}
	return p
}

func isWindowsPath(p string) bool {
	return len(p) >= 2 && p[1] == ':' || strings.HasPrefix(p, "//")
}

// LocalRepoKey derives a device-scoped identity without touching the local
// filesystem. Hub callers use it for paths reported by another device and for
// legacy rows that predate repository identity.
func LocalRepoKey(deviceID, directory string) string {
	p := canonicalLocalPath(directory)
	return fmt.Sprintf("local:%s:%x", deviceID, sha256.Sum256([]byte(p)))
}

// LocalRepoName is the display name paired with LocalRepoKey.
func LocalRepoName(directory string) string {
	return path.Base(canonicalLocalPath(directory))
}

// EnsureLocalSessionIdentity backfills repository identity for database rows
// written before repo_key existed. The key includes the authenticated device,
// so an old local path cannot merge with another device's same-looking path.
func EnsureLocalSessionIdentity(deviceID string, item model.Session) model.Session {
	if item.RepoKey != "" {
		return item
	}
	item.RepoKey = LocalRepoKey(deviceID, item.CWD)
	item.RepoName = LocalRepoName(item.CWD)
	item.LocalOnly = true
	item.Project = ProjectFromCWD(item.CWD)
	return item
}

// localKey resolves symlinks when possible, but never lets a slow filesystem
// block a refresh beyond the caller's deadline. EvalSymlinks itself has no
// cancellation API, so at most one goroutine per path is allowed to remain in
// flight and a global semaphore bounds the total number of late syscalls;
// the result channel is buffered so a late completion cannot block.
func localKey(ctx context.Context, deviceID, directory string) string {
	p := resolveLocalPath(ctx, directory)
	return LocalRepoKey(deviceID, p)
}

func resolveLocalPath(ctx context.Context, directory string) string {
	p := filepath.Clean(directory)
	select {
	case <-ctx.Done():
		return p
	default:
	}
	localResolve.Lock()
	if _, ok := localResolve.inFlight[p]; ok {
		localResolve.Unlock()
		return p
	}
	select {
	case localResolve.sem <- struct{}{}:
		localResolve.inFlight[p] = struct{}{}
		localResolve.Unlock()
	default:
		localResolve.Unlock()
		return p
	}
	resolved := make(chan string, 1)
	go func() {
		defer func() {
			localResolve.Lock()
			delete(localResolve.inFlight, p)
			<-localResolve.sem
			localResolve.Unlock()
		}()
		if value, err := evalSymlinks(p); err == nil {
			resolved <- value
		} else {
			resolved <- p
		}
	}()
	select {
	case p = <-resolved:
	case <-ctx.Done():
	}
	return p
}

// ScopeWorkspace treats a runner observation as untrusted. The authenticated
// device owns local identities and URL-derived keys are always canonical.
func ScopeWorkspace(deviceID string, w model.RepoWorkspace) model.RepoWorkspace {
	w.DeviceID, w.DeviceName, w.Online = deviceID, "", false
	w.Project = ProjectFromCWD(w.CWD)
	key := ""
	if w.IsGit {
		key = NormalizeRemoteURL(w.RemoteURL)
		w.RemoteURL = SanitizedRemote(w.RemoteURL)
	} else {
		w.RemoteURL = ""
	}
	w.RepoKey = key
	w.LocalOnly = w.RepoKey == ""
	if w.LocalOnly {
		dir := w.CommonDir
		if dir == "" {
			dir = w.WorktreeRoot
		}
		if dir == "" {
			dir = w.CWD
		}
		// Runner paths may belong to another OS, so do not resolve them on Hub.
		w.RepoKey = LocalRepoKey(deviceID, dir)
		nameDir := w.WorktreeRoot
		if nameDir == "" {
			nameDir = w.CWD
		}
		if nameDir == "" {
			nameDir = dir
		}
		w.RepoName = LocalRepoName(nameDir)
	} else {
		w.RepoName = path.Base(strings.TrimPrefix(w.RepoKey, "git:"))
	}
	if !w.IsGit || !commitPattern.MatchString(w.HeadSHA) {
		w.HeadSHA = ""
		w.StatusKnown = false
		w.Clean = false
	}
	if !w.IsGit {
		w.HeadSHA = ""
		w.StatusKnown = false
	}
	if !w.StatusKnown {
		w.Clean = false
	}
	return w
}
