package codecheckpoint

import (
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"unicode"
)

// Push sends one checkpoint ref to an explicit remote. It never picks a default remote. It
// requires RemoteRef to equal the manifest's ref under RefPrefix, and it pushes only that
// one refspec. Before and after the push it records the remote's heads and tags, and it
// returns ErrRemoteMutated if they differ.
//
// The push is not forced. A ref that already holds a different, unrelated snapshot is
// rejected by the remote as non-fast-forward.
func Push(ctx context.Context, req PushRequest) error {
	m := req.Manifest
	if err := validateManifest(m); err != nil {
		return err
	}
	if err := validateRemote(req.Remote); err != nil {
		return err
	}
	if req.RemoteRef != m.RefName || !strings.HasPrefix(req.RemoteRef, RefPrefix) {
		return fmt.Errorf("%w: remote ref %q must equal the checkpoint ref %q", ErrInvalidRequest, req.RemoteRef, m.RefName)
	}
	bundleAbs, err := filepath.Abs(req.BundlePath)
	if err != nil {
		return err
	}
	sum, err := fileSHA256(bundleAbs)
	if err != nil {
		return err
	}
	if sum != m.BundleSHA256 {
		return fmt.Errorf("%w: bundle sha256 %s, manifest records %s", ErrVerify, sum, m.BundleSHA256)
	}
	repo, cleanup, err := importBundle(ctx, bundleAbs, m)
	if err != nil {
		return err
	}
	defer cleanup()

	before, err := lsRemoteHeadsTags(ctx, repo, req.Remote)
	if err != nil {
		return err
	}
	if _, err := runGit(ctx, gitOptions{Dir: repo, Redact: []string{req.Remote}},
		"push", "--porcelain", "--no-verify", "--no-follow-tags", "--atomic",
		req.Remote, req.RemoteRef+":"+req.RemoteRef); err != nil {
		return err
	}
	after, err := lsRemoteHeadsTags(ctx, repo, req.Remote)
	if err != nil {
		return err
	}
	if after != before {
		return fmt.Errorf("%w: refs/heads or refs/tags differ after pushing %s", ErrRemoteMutated, req.RemoteRef)
	}
	return nil
}

// validateRemote accepts a path or URL only. It rejects empty values, option-like values,
// control characters, the ext:: transport, and URLs that carry credentials, so no secret
// reaches the command line.
func validateRemote(remote string) error {
	if remote == "" || strings.HasPrefix(remote, "-") {
		return fmt.Errorf("%w: remote must be an explicit path or URL", ErrInvalidRequest)
	}
	for _, r := range remote {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("%w: remote contains whitespace or control characters", ErrInvalidRequest)
		}
	}
	if strings.Contains(remote, "::") {
		return fmt.Errorf("%w: remote helpers are not allowed", ErrInvalidRequest)
	}
	if u, err := url.Parse(remote); err == nil && u.User != nil {
		return fmt.Errorf("%w: remote must not embed credentials", ErrInvalidRequest)
	}
	return nil
}

// lsRemoteHeadsTags returns the remote's refs/heads and refs/tags listing, which must not
// change during a checkpoint push.
func lsRemoteHeadsTags(ctx context.Context, repo, remote string) (string, error) {
	out, err := runGit(ctx, gitOptions{Dir: repo, Redact: []string{remote}}, "ls-remote", "--heads", "--tags", remote)
	if err != nil {
		return "", err
	}
	return string(out), nil
}
