// Package pathidentity holds the path comparison and canonicalization rules
// shared by native-session identity, terminal copy locks and workspace keys.
// The functions deliberately stay separate: each answers a different question,
// and merging them would change Windows, symlink or workspace behaviour.
package pathidentity

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// SameExisting compares filesystem identity, including Windows short-path
// aliases. Both paths must exist; spelling alone is never proof of identity.
func SameExisting(a, b string) bool {
	left, err := os.Stat(a)
	if err != nil {
		return false
	}
	right, err := os.Stat(b)
	return err == nil && os.SameFile(left, right)
}

// NormalizeNative removes Windows long-path prefixes and cleans a native path.
func NormalizeNative(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if runtime.GOOS == "windows" {
		switch {
		case strings.HasPrefix(path, `\\?\UNC\`):
			path = `\\` + path[len(`\\?\UNC\`):]
		case strings.HasPrefix(path, `\\?\`):
			path = path[len(`\\?\`):]
		}
	}
	return filepath.Clean(path)
}

// SameNative compares two native paths lexically. Windows paths are
// case-insensitive; empty values never match.
func SameNative(a, b string) bool {
	a = NormalizeNative(a)
	b = NormalizeNative(b)
	if a == "" || b == "" {
		return false
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// SameHome compares native home directories, falling back to resolved symlink
// targets when the lexical forms differ.
func SameHome(left, right string) bool {
	if strings.EqualFold(filepath.Clean(left), filepath.Clean(right)) {
		return true
	}
	l, lerr := filepath.EvalSymlinks(left)
	r, rerr := filepath.EvalSymlinks(right)
	return lerr == nil && rerr == nil && strings.EqualFold(l, r)
}

// CanonicalHome returns the copy-lock identity of a native home: absolute,
// symlink-resolved, cleaned and lower-cased on Windows.
func CanonicalHome(home string) string {
	if absolute, err := filepath.Abs(home); err == nil {
		home = absolute
	}
	if resolved, err := filepath.EvalSymlinks(home); err == nil {
		home = resolved
	}
	home = filepath.Clean(home)
	if runtime.GOOS == "windows" {
		home = strings.ToLower(home)
	}
	return home
}

// Workspace returns the stable comparison key for a workspace path: slash
// separators, lower-case drive or UNC prefix, no trailing slash.
func Workspace(path string) string {
	path = strings.ReplaceAll(path, "\\", "/")
	if (len(path) > 1 && path[1] == ':') || strings.HasPrefix(path, "//") {
		path = strings.ToLower(path)
	}
	return strings.TrimRight(path, "/")
}
