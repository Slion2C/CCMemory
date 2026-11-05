package gitcheckpoint

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	"agentrepo/internal/sessions"
)

var scpHost = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]*$`)
var remoteName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_./-]*$`)

// portableURL accepts network Git transports only. Keep repository path case
// and SCP relative-path semantics, strip HTTP credentials, tokens and fragments.
func portableURL(raw string) string {
	if raw == "" || strings.IndexFunc(raw, unicode.IsControl) >= 0 || strings.Contains(raw, "\\") || sessions.NormalizeRemoteURL(raw) == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		host, path, ok := strings.Cut(raw, ":")
		if !ok || strings.HasPrefix(path, ":") || strings.HasPrefix(path, "-") || strings.ContainsAny(path, "?#") {
			return ""
		}
		if user, name, ok := strings.Cut(host, "@"); ok {
			if user != "git" {
				return ""
			}
			host = name
		}
		if !scpHost.MatchString(host) {
			return ""
		}
		// SSH uses the destination's configured user unless the source specifies git.
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil || strings.HasPrefix(u.Hostname(), "-") || strings.ContainsAny(u.Path, "\r\n\x00") {
		return ""
	}
	switch u.Scheme {
	case "http", "https", "git":
		u.User = nil
	case "ssh":
		if u.User != nil {
			if u.User.Username() != "git" {
				return ""
			}
			u.User = url.User("git")
		}
	default:
		return ""
	}
	u.RawQuery, u.Fragment, u.ForceQuery = "", "", false
	return u.String()
}

func RemoteURL(ctx context.Context, dir, name string) string {
	if !remoteName.MatchString(name) {
		return ""
	}
	raw, err := (repository{dir: dir}).run(ctx, nil, "config", "--get", "remote."+name+".url")
	if err != nil {
		return ""
	}
	return portableURL(raw)
}

// CreateBacking initializes a private repository for fetching the exact
// checkpoint ref. It never checks out or modifies a user's existing clone.
func CreateBacking(ctx context.Context, dest string, w sessions.WorkspaceCheckpoint) error {
	if !remoteName.MatchString(w.Remote) {
		return errors.New("检查点远程名称无效，请选择已有仓库")
	}
	remote := portableURL(w.RemoteURL)
	identity := portableURL(w.IdentityURL)
	if w.Remote == "origin" && remote == "" && w.RemoteURL == "" && strings.HasPrefix(w.RepoKey, "git:") {
		// Earlier checkpoints carried only their canonical repository identity.
		remote = portableURL("https://" + strings.TrimPrefix(w.RepoKey, "git:") + ".git")
	}
	if remote == "" || (sessions.NormalizeRemoteURL(remote) != w.RepoKey && (w.Remote == "origin" || identity == "" || sessions.NormalizeRemoteURL(identity) != w.RepoKey)) {
		return errors.New("缺少可跨设备使用的 Git 远程地址，请选择已有仓库")
	}
	parent := filepath.Dir(dest)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, ".repo-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	r := repository{dir: tmp}
	args := []string{"init"}
	if len(w.Commit) == 64 {
		args = append(args, "--object-format=sha256")
	}
	if _, err := r.run(ctx, nil, args...); err != nil {
		return err
	}
	if _, err := r.run(ctx, nil, "remote", "add", "--", w.Remote, remote); err != nil {
		return err
	}
	if w.Remote != "origin" && identity != "" {
		if _, err := r.run(ctx, nil, "remote", "add", "origin", identity); err != nil {
			return err
		}
	}
	if _, err := r.run(ctx, nil, "config", "remote.pushDefault", w.Remote); err != nil {
		return err
	}
	return os.Rename(tmp, dest)
}
