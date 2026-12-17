package codecheckpoint

import (
	"fmt"
	"path"
	"regexp"
	"strings"
)

// Exclusion reasons written to the manifest.
const (
	ReasonSensitiveEnv        = "sensitive-env"
	ReasonSensitiveCredential = "sensitive-credential"
	ReasonCache               = "cache"
	ReasonAgentrepoState      = "agentrepo-state"
	ReasonVCSMetadata         = "vcs-metadata"
	ReasonUserPattern         = "user-pattern"
	ReasonGitignored          = "gitignored"
)

// builtinRules names the built-in rule set. Manifests record it so a verifier knows which
// rules were applied.
const builtinRules = "agentrepo-code-checkpoint/v1: .env*, .agentrepo/, credential files and keys, " +
	"cache directories, OS metadata, .git"

var cacheNames = map[string]bool{
	"node_modules":  true,
	"__pycache__":   true,
	".pytest_cache": true,
	".mypy_cache":   true,
	".ruff_cache":   true,
	".venv":         true,
	".cache":        true,
	".next":         true,
	".turbo":        true,
	".gradle":       true,
	".tox":          true,
	".DS_Store":     true,
	"Thumbs.db":     true,
}

var credentialNames = map[string]bool{
	"id_rsa":           true,
	"id_dsa":           true,
	"id_ecdsa":         true,
	"id_ed25519":       true,
	".netrc":           true,
	".npmrc":           true,
	".pypirc":          true,
	".git-credentials": true,
	".htpasswd":        true,
	"credentials":      true,
	"credentials.json": true,
	"secrets.json":     true,
}

var credentialExts = map[string]bool{
	".pem": true, ".key": true, ".p8": true, ".p12": true, ".pfx": true,
	".jks": true, ".keystore": true, ".kdbx": true, ".ppk": true,
}

var (
	// A lineage checkpoint ID is "checkpoint-" plus a 64 hex digest, 75 characters. The
	// binding carries that exact ID, so the segment limit must accept it.
	segmentPattern  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,95}$`)
	reservedWinName = regexp.MustCompile(`(?i)^(CON|PRN|AUX|NUL|COM[0-9]|LPT[0-9])(\..*)?$`)
	shortGitName    = regexp.MustCompile(`(?i)^git~[0-9]+$`)
)

// validateRelPath accepts only a clean, relative, slash-separated path that stays inside its
// root. The checks apply on every platform, because a checkpoint captured on Linux may be
// restored on Windows. A path is rejected if it:
//   - is empty, absolute, or has a drive letter;
//   - has "." or ".." segments, empty segments, backslashes or NUL;
//   - enters a .git directory, in any letter case or as the 8.3 name GIT~1;
//   - contains an NTFS-unsafe character (<>:"|?*), such as an alternate data stream colon,
//     or a control character;
//   - ends a segment with a space or dot, which Windows strips;
//   - uses a reserved Windows device name (CON, PRN, AUX, NUL, COMn, LPTn), with or without an
//     extension.
func validateRelPath(rel string) error {
	if rel == "" || len(rel) > 4096 {
		return fmt.Errorf("%w: path length %d", ErrUnsafePath, len(rel))
	}
	if strings.ContainsAny(rel, "\x00\\") {
		return fmt.Errorf("%w: %q contains a backslash or NUL", ErrUnsafePath, rel)
	}
	if strings.HasPrefix(rel, "/") || (len(rel) >= 2 && rel[1] == ':') {
		return fmt.Errorf("%w: %q is absolute", ErrUnsafePath, rel)
	}
	for _, seg := range strings.Split(rel, "/") {
		switch {
		case seg == "" || seg == "." || seg == "..":
			return fmt.Errorf("%w: %q has an invalid segment", ErrUnsafePath, rel)
		case strings.EqualFold(seg, ".git") || shortGitName.MatchString(seg):
			return fmt.Errorf("%w: %q enters a git directory", ErrUnsafePath, rel)
		case strings.ContainsAny(seg, `<>:"|?*`) || hasControlChar(seg):
			return fmt.Errorf("%w: %q has a character that NTFS cannot store or that is a control character", ErrUnsafePath, rel)
		case strings.HasSuffix(seg, " ") || strings.HasSuffix(seg, "."):
			return fmt.Errorf("%w: %q has a trailing space or dot, which Windows strips", ErrUnsafePath, rel)
		case reservedWinName.MatchString(seg):
			return fmt.Errorf("%w: %q uses a reserved Windows device name", ErrUnsafePath, rel)
		}
	}
	return nil
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// validateFileSet rejects a set of file paths that cannot be restored on a case-insensitive
// filesystem. It rejects two paths that differ only by case, and a path that is also a
// directory prefix of another path, in any case.
func validateFileSet(paths []string) error {
	lower := make(map[string]string, len(paths))
	for _, p := range paths {
		l := strings.ToLower(p)
		if other, ok := lower[l]; ok {
			return fmt.Errorf("%w: %q and %q differ only by case", ErrUnsupported, other, p)
		}
		lower[l] = p
	}
	for _, p := range paths {
		segs := strings.Split(p, "/")
		for i := 1; i < len(segs); i++ {
			prefix := strings.ToLower(strings.Join(segs[:i], "/"))
			if other, ok := lower[prefix]; ok {
				return fmt.Errorf("%w: %q is a file and a directory prefix of %q", ErrUnsupported, other, p)
			}
		}
	}
	return nil
}

// exclusionReason returns why rel is left out of a checkpoint, or "" when it is kept.
// rel must already pass validateRelPath.
func exclusionReason(rel string, extra []string) string {
	segs := strings.Split(rel, "/")
	base := segs[len(segs)-1]
	lower := strings.ToLower(base)
	for _, s := range segs {
		switch {
		case s == ".agentrepo":
			return ReasonAgentrepoState
		case strings.EqualFold(s, ".git"):
			return ReasonVCSMetadata
		case cacheNames[s]:
			return ReasonCache
		}
	}
	switch {
	case strings.HasPrefix(lower, ".env"):
		return ReasonSensitiveEnv
	case credentialNames[lower], credentialExts[path.Ext(lower)]:
		return ReasonSensitiveCredential
	}
	for _, pat := range extra {
		if matchUserPattern(pat, rel, base) {
			return ReasonUserPattern
		}
	}
	return ""
}

// ExcludedReason reports why a worktree-relative path must not be copied into a
// checkpoint, or "" when it may be. It applies only the built-in rules; a
// caller with its own policy adds them on top. A path that is not a clean,
// relative, portable path returns an error instead of a reason, so a caller
// cannot mistake "unusable" for "allowed".
//
// It exists for the Hub workspace supplements, which copy bytes outside Git and
// must apply the same credential and cache refusals the Git side already applies.
// ReasonAgentRuntime marks local Agent runtime/credential directories that a
// plain-directory checkpoint never copies into the Hub.
const ReasonAgentRuntime = "agent-runtime"

func ExcludedReason(rel string) (string, error) {
	if err := validateRelPath(rel); err != nil {
		return "", err
	}
	return exclusionReason(rel, nil), nil
}

func matchUserPattern(pat, rel, base string) bool {
	if strings.HasSuffix(pat, "/") {
		return strings.HasPrefix(rel, pat) || strings.Contains("/"+rel, "/"+pat)
	}
	if ok, _ := path.Match(pat, rel); ok {
		return true
	}
	ok, _ := path.Match(pat, base)
	return ok
}

// validateExtraPatterns rejects empty patterns and patterns that could match outside the
// tree, so a misconfigured policy fails early.
func validateExtraPatterns(pats []string) error {
	for _, p := range pats {
		if p == "" || strings.Contains(p, "..") || strings.ContainsAny(p, "\x00\\") || strings.HasPrefix(p, "/") {
			return fmt.Errorf("%w: exclude pattern %q", ErrInvalidRequest, p)
		}
		if _, err := path.Match(strings.TrimSuffix(p, "/"), ""); err != nil {
			return fmt.Errorf("%w: exclude pattern %q: %v", ErrInvalidRequest, p, err)
		}
	}
	return nil
}

// validateIdentifier checks a checkpoint ID or session key used in file names and refs.
func validateIdentifier(kind, s string) error {
	if !segmentPattern.MatchString(s) || strings.Contains(s, "..") || strings.HasSuffix(s, ".lock") {
		return fmt.Errorf("%w: %s %q", ErrInvalidRequest, kind, s)
	}
	return nil
}

// refNameFor builds the legacy checkpoint-scoped ref name.
func refNameFor(sessionKey, checkpointID string) string {
	if sessionKey == "" {
		return RefPrefix + checkpointID
	}
	return RefPrefix + sessionKey + "/" + checkpointID
}

// snapshotRefName is the content-addressed ref for one snapshot. Equal trees
// share one bundle and one manifest even when they belong to different
// checkpoints.
func snapshotRefName(snapshotSHA string) string {
	return RefPrefix + "snapshots/" + snapshotSHA
}

func snapshotBundleName(snapshotSHA string) string {
	return snapshotSHA + bundleSuffix
}
