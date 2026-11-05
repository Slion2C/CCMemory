package app

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/platform/datalock"
)

const attemptLedgerVersion = 2
const attemptFailedPrepublication = "failed-prepublication"
const attemptRetired = "retired"

type attemptRetirement struct {
	At                 time.Time `json:"at"`
	ExpectedLedgerHash string    `json:"expectedLedgerHash"`
	Scope              string    `json:"scope"`
	Archive            string    `json:"archive"`
}

type attemptLedger struct {
	AttemptID    string              `json:"attemptId,omitempty"`
	CodeVerified bool                `json:"codeVerified,omitempty"`
	FailureStage string              `json:"failureStage,omitempty"`
	LineageID    string              `json:"lineageId,omitempty"`
	RunID        string              `json:"runId,omitempty"`
	Retirement   *attemptRetirement  `json:"retirement,omitempty"`
	Version      int                 `json:"version"`
	Owner        string              `json:"owner"`
	DataDir      string              `json:"dataDir"`
	Dir          string              `json:"dir"`
	Worktree     string              `json:"worktree"`
	Checkpoint   string              `json:"checkpoint"`
	State        string              `json:"state"`
	Publication  *attemptPublication `json:"publication,omitempty"`
}

type attemptPublication struct {
	Agent    string `json:"agent"`
	Home     string `json:"home"`
	NativeID string `json:"nativeId"`
	CWD      string `json:"cwd"`
}

// Reject links at every existing component, including ancestors of DataDir.
// Missing descendants are allowed only while creating a fresh owned attempt.
func plainAbsolutePath(path string, allowMissing bool) (string, error) {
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
			return "", fmt.Errorf("linked or irregular path: %s", current)
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}
	return filepath.Clean(abs), nil
}

func withinPath(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel)
}

func ledgerPath(a codeAttempt) string { return filepath.Join(a.dir, "attempt.json") }

func newAttemptLedger(dataDir, checkpoint string, a codeAttempt) error {
	base, err := plainAbsolutePath(dataDir, false)
	if err != nil {
		return err
	}
	dir, err := plainAbsolutePath(a.dir, false)
	if err != nil {
		return err
	}
	if !withinPath(base, dir) {
		return fmt.Errorf("attempt escapes data directory")
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	return saveAttemptLedger(a, attemptLedger{AttemptID: hex.EncodeToString(nonce[:]), Version: attemptLedgerVersion, Owner: "agentrepo/code-restore", DataDir: base, Dir: dir, Worktree: filepath.Join(dir, "wt"), Checkpoint: checkpoint, State: attemptInProgress})
}

func saveAttemptLedger(a codeAttempt, l attemptLedger) error {
	raw, err := json.Marshal(l)
	if err != nil {
		return err
	}
	return atomicfile.Write(ledgerPath(a), raw)
}

func readAttemptLedger(a codeAttempt) (attemptLedger, error) {
	var l attemptLedger
	if _, err := plainAbsolutePath(ledgerPath(a), false); err != nil {
		return l, err
	}
	raw, err := os.ReadFile(ledgerPath(a))
	if err != nil {
		return l, err
	}
	if err = json.Unmarshal(raw, &l); err != nil {
		return l, err
	}
	if (l.Version != 1 && l.Version != attemptLedgerVersion) || (l.Version == 2 && len(l.AttemptID) != 32) || l.Owner != "agentrepo/code-restore" || !sameAttemptPath(l.Dir, a.dir) || !sameAttemptPath(l.Worktree, a.wt) {
		return l, fmt.Errorf("unrecognized attempt ownership ledger")
	}
	return l, nil
}

func sameAttemptPath(a, b string) bool { return filepath.Clean(a) == filepath.Clean(b) }

// The attempt-local lock never reclaims or deletes an existing lock file.
func lockCodeAttempt(a codeAttempt) (func(), error) {
	lock, err := datalock.Acquire(filepath.Join(a.dir, ".restore-lock"))
	if err != nil {
		return nil, err
	}
	return func() { _ = lock.Unlock(); _ = lock.Close() }, nil
}

// Persist the intent before the first native write. A crash at any later point
// leaves durable cwd/home references even if native-ok was never recorded.
func applyWithAttemptIntent(a codeAttempt, agent, home, nativeID string, apply func() error) error {
	if a.dir == "" {
		return apply()
	}
	unlock, err := lockCodeAttempt(a)
	if err != nil {
		return err
	}
	defer unlock()
	l, err := readAttemptLedger(a)
	if err != nil {
		return err
	}
	if l.Retirement != nil || l.State != attemptCodeOK || l.Publication != nil {
		return fmt.Errorf("attempt does not permit native publication")
	}
	canonicalHome, err := plainAbsolutePath(home, false)
	if err != nil {
		return err
	}
	l.Publication = &attemptPublication{Agent: agent, Home: canonicalHome, NativeID: nativeID, CWD: l.Worktree}
	l.State = "publication-intent"
	if err = saveAttemptLedger(a, l); err != nil {
		return err
	}
	return apply()
}
