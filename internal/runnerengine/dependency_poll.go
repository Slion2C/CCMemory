package runnerengine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"agentrepo/internal/agentstate"
	"agentrepo/internal/live"
	"agentrepo/internal/sessions"
)

const (
	dependencyPollInterval = 30 * time.Second
	dependencyPollEntries  = 4096
	dependencyPollDepth    = 32
)

var errDependencyPollLimit = errors.New("dependency metadata inventory exceeds the bounded poll limit")

// pollDependencies is a wake-up hint, not a content or recovery proof. It never
// reads a companion body, and never calls Collect (which can parse native files).
// The sender still computes and verifies the complete closure before uploading.
func (l *LiveSync) pollDependencies(ctx context.Context, now time.Time, item sessions.Session, lineageID string, tr *sourceTrack) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if now.Before(tr.dependencyNext) {
		return nil
	}
	tr.dependencyNext = now.Add(dependencyPollInterval)
	fingerprint, err := l.dependencyMetadata(ctx, item, lineageID)
	if err != nil {
		// A bounded hint must not become a new admission gate. In particular, a
		// large inventory wakes the normal strict sender rather than silently
		// disabling dependencies or permanently blocking existing delta uploads.
		if ctx.Err() == nil {
			markDeltaDirty(tr, now)
		}
		return err
	}
	if tr.dependencySampled && fingerprint != tr.dependencyFingerprint {
		markDeltaDirty(tr, now)
	}
	tr.dependencySampled = true
	tr.dependencyFingerprint = fingerprint
	return nil
}

func markDeltaDirty(tr *sourceTrack, now time.Time) {
	tr.deltaChanged = now
	if tr.deltaDirty.IsZero() {
		tr.deltaDirty = now
	}
}

// dependencyMetadata inventories only the adapter's session-specific companion
// root and this ledger's declared dependencies. Claude's SessionDir is the UUID
// directory next to its transcript; Codex has no SessionDir, so this never walks
// a whole project, Agent home, or Codex date directory.
func (l *LiveSync) dependencyMetadata(ctx context.Context, item sessions.Session, lineageID string) (string, error) {
	adapter, ok := l.engine.For(item.Agent)
	if !ok {
		return "", fmt.Errorf("missing %s dependency adapter", item.Agent)
	}
	// A session with no native files has no dependency closure to inventory.
	if _, opaque := adapter.(agentstate.OpaquePackageAdapter); opaque {
		return "", nil
	}
	layout, err := adapter.Layout(item)
	if err != nil {
		return "", err
	}
	stamps := make(map[string]string)
	remaining := dependencyPollEntries
	add := func(path string, info os.FileInfo) error {
		if _, exists := stamps[path]; exists {
			return nil
		}
		if len(stamps) >= dependencyPollEntries {
			return errDependencyPollLimit
		}
		if info == nil {
			stamps[path] = "missing"
		} else {
			stamps[path] = fmt.Sprintf("%d|%d|%d", info.Size(), info.ModTime().UnixNano(), info.Mode())
		}
		return nil
	}
	var walk func(string, int) error
	walk = func(dir string, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if depth > dependencyPollDepth {
			return errDependencyPollLimit
		}
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) {
			return add(dir, nil)
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("dependency inventory root is not a plain directory")
		}
		if err := add(dir, info); err != nil {
			return err
		}
		f, err := os.Open(dir)
		if err != nil {
			return err
		}
		defer f.Close()
		for {
			if err := ctx.Err(); err != nil {
				return err
			}
			// ReadDir(n), unlike WalkDir/os.ReadDir, does not allocate a whole
			// arbitrarily large directory before our entry bound can apply.
			entries, readErr := f.ReadDir(128)
			for _, entry := range entries {
				if remaining == 0 {
					return errDependencyPollLimit
				}
				remaining--
				path := filepath.Join(dir, entry.Name())
				if entry.Type()&os.ModeSymlink != 0 {
					return fmt.Errorf("dependency inventory contains a symlink")
				}
				if entry.IsDir() {
					if err := walk(path, depth+1); err != nil {
						return err
					}
					continue
				}
				if agentstate.IsCredentialName(entry.Name()) {
					continue
				}
				info, err := entry.Info()
				if err != nil {
					return err
				}
				if !info.Mode().IsRegular() {
					return fmt.Errorf("dependency inventory contains a non-regular file")
				}
				if err := add(path, info); err != nil {
					return err
				}
			}
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			if readErr != nil {
				return readErr
			}
		}
	}
	if layout.SessionDir != "" {
		if err := walk(layout.SessionDir, 0); err != nil {
			return "", err
		}
	}
	ledger, ok, err := (livesync.LedgerStore{Dir: l.dir}).Load(lineageID)
	if err != nil {
		return "", err
	}
	if ok {
		for _, dep := range ledger.Baseline.Dependencies {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			if err := agentstate.ValidateLogicalPath(dep.Logical); err != nil {
				return "", err
			}
			path := filepath.Join(item.Home, filepath.FromSlash(dep.Logical))
			if _, exists := stamps[path]; exists {
				continue
			}
			if remaining == 0 {
				return "", errDependencyPollLimit
			}
			remaining--
			info, err := os.Lstat(path)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
			if err := add(path, info); err != nil {
				return "", err
			}
		}
	}
	keys := make([]string, 0, len(stamps))
	for path := range stamps {
		keys = append(keys, path)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, path := range keys {
		// NUL cannot occur in a native path; it separates path and metadata.
		_, _ = io.WriteString(h, strings.Join([]string{path, stamps[path], ""}, "\x00"))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
