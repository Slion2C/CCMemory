package safefs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Within reports whether path lies strictly below root. Both operands are used
// as given; the check is lexical and never resolves links. Callers pass clean
// absolute paths.
func Within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != "." && rel != ".." &&
		!strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel)
}

// WithinOrEqual reports whether path is root itself or lies below it. The check
// is lexical and never resolves links.
func WithinOrEqual(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." &&
		!strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel)
}

// PlainAbsolutePath rejects links and irregular entries at every existing
// path component, including ancestors. Missing descendants are allowed only
// when allowMissing is true, as while creating a fresh owned attempt.
func PlainAbsolutePath(path string, allowMissing bool) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	current := abs
	for {
		info, err := os.Lstat(current)
		if err != nil {
			if !allowMissing || !os.IsNotExist(err) {
				return "", err
			}
		} else if info.Mode()&os.ModeSymlink != 0 || info.Mode()&os.ModeIrregular != 0 {
			return "", fmt.Errorf("%w: %s", ErrLinkedPath, current)
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}
	return filepath.Clean(abs), nil
}
