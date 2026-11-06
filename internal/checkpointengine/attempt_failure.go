package checkpointengine

import (
	"agentrepo/internal/platform/atomicfile"
	"fmt"
	"os"
	"path/filepath"
)

// A failed stage can retire only before the first native publication intent.
// Existing native data is unknown, even if this invocation never called Apply.
func markAttemptPrepublicationFailure(a Attempt, stage, lineageID, runID, home string) error {
	if a.dir == "" {
		return nil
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
	if stage == "" || lineageID == "" || runID == "" {
		return fmt.Errorf("failure requires stage, lineage and Run identity")
	}
	if l.Version != 2 || !l.CodeVerified || l.State != attemptCodeOK || l.Publication != nil || l.Retirement != nil {
		return fmt.Errorf("attempt is not a new verified unpublished candidate")
	}
	for _, name := range []string{"sessions", "archived_sessions", "projects", "history.jsonl", "session_index.jsonl"} {
		if _, err = os.Lstat(filepath.Join(home, name)); err == nil {
			return fmt.Errorf("existing native data keeps attempt protected")
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	l.State = attemptFailedPrepublication
	l.FailureStage = stage
	l.LineageID = lineageID
	l.RunID = runID
	if err = saveAttemptLedger(a, l); err != nil {
		return err
	}
	return atomicfile.Write(filepath.Join(a.dir, "state"), []byte(l.State+"\n"))
}
