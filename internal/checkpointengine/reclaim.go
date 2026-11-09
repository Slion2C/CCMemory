package checkpointengine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"agentrepo/internal/platform/datalock"
	"agentrepo/internal/platform/safefs"
)

// ReclaimPreview is deliberately read-only. No state currently grants permission
// to archive: terminal code/native states and incomplete references stay protected.
type ReclaimPreview struct {
	LedgerHash  string   `json:"ledgerHash,omitempty"`
	Attempt     string   `json:"attempt"`
	Disposition string   `json:"disposition"`
	Reasons     []string `json:"reasons"`
}

func previewCodeAttempt(ctx context.Context, dataDir, path string) ReclaimPreview {
	p := ReclaimPreview{Attempt: path, Disposition: "protected", Reasons: []string{}}
	add := func(reason string) { p.Reasons = append(p.Reasons, reason) }
	base, err := safefs.PlainAbsolutePath(dataDir, false)
	if err != nil {
		add("data-path: " + err.Error())
		return p
	}
	dir, err := safefs.PlainAbsolutePath(path, false)
	if err != nil {
		add("attempt-path: " + err.Error())
		return p
	}
	root := filepath.Join(base, "runner", "code-restore")
	rel, err := filepath.Rel(root, dir)
	parts := strings.Split(rel, string(os.PathSeparator))
	if err != nil || !safefs.Within(root, dir) || len(parts) != 3 || parts[1] != "attempts" || !strings.HasPrefix(parts[2], "attempt-") {
		add("path-outside-owned-attempt-layout")
		return p
	}
	a := Attempt{dir: dir, wt: filepath.Join(dir, "wt")}
	l, err := readAttemptLedger(a)
	if err != nil {
		add("ownership-ledger-missing-or-unknown: " + err.Error())
		return p
	}
	// Owned attempts already have a lock directory. Preview never creates one
	// for a historical or partially-created directory.
	if _, err := safefs.PlainAbsolutePath(filepath.Join(dir, ".restore-lock", "server.lock"), false); err != nil {
		add("restore-lock-missing-or-unknown")
		return p
	}
	unlock, err := lockCodeAttempt(a)
	if err != nil {
		add("restore-lock-held-or-unknown: " + err.Error())
		return p
	}
	defer unlock()
	l, err = readAttemptLedger(a)
	if err != nil {
		add("ownership-ledger-missing-or-unknown: " + err.Error())
		return p
	}
	if !sameAttemptPath(l.DataDir, base) || l.Checkpoint != parts[0] {
		add("ownership-ledger-path-mismatch")
		return p
	}
	if digest, hashErr := attemptLedgerHash(a); hashErr == nil {
		p.LedgerHash = digest
	} else {
		add("ledger-hash-unknown")
	}
	add("state-protected: " + l.State)
	if l.Publication != nil {
		add("native-publication-intent: " + l.Publication.CWD)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		add("attempt-list-error: " + err.Error())
		return p
	}
	for _, e := range entries {
		if e.Name() != "wt" && e.Name() != "state" && e.Name() != "attempt.json" && e.Name() != ".restore-lock" {
			add("extra-attempt-entry: " + e.Name())
		}
	}
	if _, err := safefs.PlainAbsolutePath(a.wt, false); err != nil {
		add("worktree-path: " + err.Error())
	} else {
		walkErr := filepath.WalkDir(a.wt, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.Type()&os.ModeSymlink != 0 || entry.Type()&os.ModeIrregular != 0 {
				return fmt.Errorf("linked worktree entry: %s", path)
			}
			return nil
		})
		if walkErr != nil {
			add("worktree-scan-unknown: " + walkErr.Error())
		}
		raw, err := reclaimGit(ctx, a.wt, "status", "--porcelain=v1", "--untracked-files=all", "--ignored=matching")
		if err != nil {
			add("git-status-unknown: " + err.Error())
		} else if len(raw) > 0 {
			add("git-dirty-untracked-or-ignored")
		}
	}
	// This phase intentionally makes no negative-reference inference. The complete
	// run/native-home reference scan is a prerequisite for a future archive command.
	add("reference-scan-incomplete-no-archive")
	return p
}

func reclaimGit(ctx context.Context, dir string, args ...string) ([]byte, error) {
	full := []string{"-C", dir, "-c", "core.fsmonitor=false", "-c", "core.hooksPath=" + os.DevNull, "-c", "gc.auto=0"}
	cmd := exec.CommandContext(ctx, "git", append(full, args...)...)
	hideRestoreCommand(cmd)
	for _, value := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(value), "GIT_") {
			cmd.Env = append(cmd.Env, value)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_OPTIONAL_LOCKS=0", "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("git probe: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return out, nil
}

func listCodeAttempts(dataDir string) ([]string, error) {
	root := filepath.Join(dataDir, "runner", "code-restore")
	if _, err := safefs.PlainAbsolutePath(root, false); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	checkpoints, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, entry := range checkpoints {
		checkpoint := filepath.Join(root, entry.Name())
		if _, err := safefs.PlainAbsolutePath(checkpoint, false); err != nil {
			return nil, err
		}
		if !entry.IsDir() {
			continue
		}
		attempts := filepath.Join(checkpoint, "attempts")
		if _, err := safefs.PlainAbsolutePath(attempts, false); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		items, err := os.ReadDir(attempts)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if strings.HasPrefix(item.Name(), "attempt-") {
				paths = append(paths, filepath.Join(attempts, item.Name()))
			}
		}
	}
	return paths, nil
}

// ReclaimOptions is the offline code-attempt inspection or retirement request.
type ReclaimOptions struct {
	DataDir            string
	Retire             bool
	Attempt            string
	ExpectedLedgerHash string
	Output             io.Writer
}

// Reclaim inspects every owned code attempt, or retires one explicit attempt.
// It is read-only unless Retire is set.
func Reclaim(ctx context.Context, opts ReclaimOptions) error {
	// Offline CLI fences the service and therefore every restore before inspection.
	if _, err := safefs.PlainAbsolutePath(opts.DataDir, false); err != nil {
		return err
	}
	lock, err := datalock.Acquire(opts.DataDir)
	if err != nil {
		return err
	}
	defer lock.Close()
	defer lock.Unlock()
	if opts.Retire {
		if opts.Attempt == "" {
			return fmt.Errorf("retirement requires one explicit attempt")
		}
		result, retireErr := retireCodeAttempt(ctx, opts.DataDir, opts.Attempt, opts.ExpectedLedgerHash)
		if retireErr != nil {
			return retireErr
		}
		out := opts.Output
		if out == nil {
			out = os.Stdout
		}
		return json.NewEncoder(out).Encode([]ReclaimPreview{result})
	}
	var paths []string
	if opts.Attempt != "" {
		paths = []string{opts.Attempt}
	} else {
		paths, err = listCodeAttempts(opts.DataDir)
		if err != nil {
			return err
		}
	}
	result := make([]ReclaimPreview, 0, len(paths))
	for _, path := range paths {
		result = append(result, previewCodeAttempt(ctx, opts.DataDir, path))
	}
	var out io.Writer = opts.Output
	if out == nil {
		out = os.Stdout
	}
	return json.NewEncoder(out).Encode(result)
}
