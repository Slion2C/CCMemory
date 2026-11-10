package checkpointengine

import (
	"agentrepo/internal/platform/atomicfile"
	"agentrepo/internal/platform/safefs"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func attemptLedgerHash(a Attempt) (string, error) {
	raw, err := os.ReadFile(ledgerPath(a))
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// This is an explicit monotonic retirement, NOT permission to move the worktree.
// The current repository has no complete reference-registration boundary.
func retireCodeAttempt(ctx context.Context, dataDir, path, expected string) (ReclaimPreview, error) {
	preview := previewCodeAttempt(ctx, dataDir, path)
	a := Attempt{dir: path, wt: filepath.Join(path, "wt")}
	if len(expected) != 64 {
		return preview, fmt.Errorf("expected-ledger-hash is required")
	}
	for _, reason := range preview.Reasons {
		if !strings.HasPrefix(reason, "state-protected: ") && reason != "reference-scan-incomplete-no-archive" {
			return preview, fmt.Errorf("attempt inspection is protected: %s", reason)
		}
	}
	unlock, err := lockCodeAttempt(a)
	if err != nil {
		return preview, err
	}
	defer unlock()
	l, err := readAttemptLedger(a)
	if err != nil {
		return preview, err
	}
	if l.Retirement != nil {
		if l.Retirement.ExpectedLedgerHash != expected {
			return preview, fmt.Errorf("retirement confirmation changed")
		}
		stateRaw, stateErr := os.ReadFile(filepath.Join(a.dir, "state"))
		if stateErr != nil || strings.TrimSpace(string(stateRaw)) != attemptRetired {
			return preview, fmt.Errorf("retired admission fenced; state publication interrupted; no move performed")
		}
		return previewCodeRetired(preview), nil
	}
	actual, err := attemptLedgerHash(a)
	if err != nil {
		return preview, err
	}
	if actual != expected {
		return preview, fmt.Errorf("attempt ledger changed; preview again")
	}
	if l.Version != 2 || !l.CodeVerified || l.State != attemptFailedPrepublication || l.Publication != nil || l.FailureStage == "" || l.RunID == "" || l.LineageID == "" {
		return preview, fmt.Errorf("only verified failed-prepublication v2 attempts may retire")
	}
	stateRaw, stateErr := os.ReadFile(filepath.Join(a.dir, "state"))
	if stateErr != nil || strings.TrimSpace(string(stateRaw)) != l.State {
		return preview, fmt.Errorf("attempt state file disagrees with ledger")
	}
	status, statusErr := reclaimGit(ctx, a.wt, "status", "--porcelain=v1", "--untracked-files=all", "--ignored=matching")
	if statusErr != nil || len(status) > 0 {
		return preview, fmt.Errorf("locked worktree status dirty or unknown")
	}
	// Parse every own receipt/spec rather than capped status views. Absence of these
	// references is still not proof about other DataDirs, native roots or the Hub.
	if err = checkRetireReferences(ctx, dataDir, a.wt, l.RunID); err != nil {
		return preview, err
	}
	l.State = attemptRetired
	l.Retirement = &attemptRetirement{At: time.Now().UTC(), ExpectedLedgerHash: expected, Scope: "current-data-dir-managed-only", Archive: "protected-no-move-reference-scope-incomplete"}
	if err = saveAttemptLedger(a, l); err != nil {
		return preview, err
	}
	if err = atomicfile.Write(filepath.Join(a.dir, "state"), []byte(l.State+"\n")); err != nil {
		return preview, err
	}
	return previewCodeRetired(preview), nil
}

func previewCodeRetired(p ReclaimPreview) ReclaimPreview {
	p.Disposition = "retired-protected"
	p.Reasons = append(p.Reasons, "retired-admission-fenced", "archive-not-performed-reference-scope-incomplete")
	return p
}

func checkRetireReferences(ctx context.Context, dataDir, worktree, runID string) error {
	for _, name := range []string{"launches", filepath.Join("runner", "protocol-runs"), filepath.Join("runner", "runs")} {
		root := filepath.Join(dataDir, name)
		if _, err := safefs.PlainAbsolutePath(root, false); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		entries, err := os.ReadDir(root)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("reference root unreadable: %s", name)
		}
		for _, entry := range entries {
			if err = ctx.Err(); err != nil {
				return err
			}
			path := filepath.Join(root, entry.Name())
			if _, err = safefs.PlainAbsolutePath(path, false); err != nil {
				return err
			}
			if entry.IsDir() {
				return fmt.Errorf("unexpected reference directory")
			}
			if !strings.HasSuffix(entry.Name(), ".json") && !strings.HasSuffix(entry.Name(), ".state") && !strings.HasSuffix(entry.Name(), ".reserve") {
				continue
			}
			info, statErr := entry.Info()
			if statErr != nil {
				return statErr
			}
			if !info.Mode().IsRegular() || info.Size() > 4<<20 {
				return fmt.Errorf("reference record type or size unknown")
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			var value any
			if json.Unmarshal(raw, &value) != nil {
				return fmt.Errorf("reference record invalid")
			}
			if referencesAttempt(value, worktree, runID) {
				return fmt.Errorf("managed record references attempt or Run")
			}
		}
	}
	return nil
}

func referencesAttempt(value any, worktree, runID string) bool {
	switch v := value.(type) {
	case string:
		if runID != "" && v == runID {
			return true
		}
		return filepath.IsAbs(v) && (sameAttemptPath(v, worktree) || safefs.Within(worktree, v))
	case []any:
		for _, item := range v {
			if referencesAttempt(item, worktree, runID) {
				return true
			}
		}
	case map[string]any:
		for _, item := range v {
			if referencesAttempt(item, worktree, runID) {
				return true
			}
		}
	}
	return false
}
