// Package gitmeta reads Git metadata without changing the index or worktree.
package gitmeta

import (
	"crypto/sha256"
	"fmt"
	"net"
	"net/url"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"agentrepo/internal/model"
)

// NormalizeRemoteURL returns an identity with no userinfo, query or fragment.
// Local/file remotes cannot establish a cross-device identity. Case folding
// of repository paths is a deliberate product rule, including on custom hosts.
func NormalizeRemoteURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "://") {
		// SCP syntax. Reject drive letters, absolute and relative local paths.
		i := strings.Index(raw, ":")
		if i <= 1 || strings.ContainsAny(raw[:i], `/\`) || strings.HasPrefix(raw, ".") {
			return ""
		}
		host := raw[:i]
		if at := strings.LastIndex(host, "@"); at >= 0 {
			host = host[at+1:]
		}
		raw = "ssh://" + host + "/" + raw[i+1:]
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "http", "https", "ssh", "git":
	default:
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || strings.ContainsAny(host, " @\\") {
		return ""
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
	p := strings.ToLower(strings.Trim(u.Path, "/"))
	p = strings.TrimSuffix(p, ".git")
	p = strings.Trim(path.Clean("/"+p), "/")
	if p == "" || strings.ContainsAny(p, "\\\x00\r\n") {
		return ""
	}
	// Escape reserved characters so a sanitized identity can itself be parsed
	// without accidentally interpreting path text as credentials or a query.
	p = (&url.URL{Path: p}).EscapedPath()
	return "git:" + host + "/" + p
}

// SanitizedRemote is the canonical display URL. Never persist the raw config.
func SanitizedRemote(raw string) string {
	key := NormalizeRemoteURL(raw)
	if key == "" {
		return ""
	}
	scheme := "ssh"
	if i := strings.Index(raw, "://"); i >= 0 {
		scheme = strings.ToLower(strings.TrimSpace(raw[:i]))
	}
	return scheme + "://" + strings.TrimPrefix(key, "git:")
}

func localKey(deviceID, directory string) string {
	p := filepath.Clean(directory)
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = resolved
	}
	p = filepath.ToSlash(p)
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	return fmt.Sprintf("local:%s:%x", deviceID, sha256.Sum256([]byte(p)))
}

// ScopeWorkspace treats a runner observation as untrusted. The authenticated
// device owns local identities and URL-derived keys are always canonical.
func ScopeWorkspace(deviceID string, w model.RepoWorkspace) model.RepoWorkspace {
	w.DeviceID, w.DeviceName, w.Online = deviceID, "", false
	w.RemoteURL = SanitizedRemote(w.RemoteURL)
	w.RepoKey = NormalizeRemoteURL(w.RemoteURL)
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
		w.RepoKey = fmt.Sprintf("local:%s:%x", deviceID, sha256.Sum256([]byte(strings.ReplaceAll(dir, `\`, "/"))))
		w.RepoName = path.Base(strings.ReplaceAll(w.WorktreeRoot, `\`, "/"))
	} else {
		w.RepoName = path.Base(strings.TrimPrefix(w.RepoKey, "git:"))
	}
	if !commitPattern.MatchString(w.HeadSHA) {
		w.HeadSHA = ""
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
