package app

import (
	"context"
	"errors"
	"os"
	"testing"

	"agentrepo/internal/runner"
	"agentrepo/internal/runnerengine"
	"agentrepo/internal/sessions/lineage"
)

func TestRemoteStartRejectsMissingObjectsBeforePreparingWorkspace(t *testing.T) {
	head := lineage.Head{Offset: 123, Records: 51, Hash: "head"}
	cp := lineage.Checkpoint{ID: "unavailable", CoversThrough: head, Recoverability: "cas_unavailable"}
	state := lineage.State{ID: "session", HistoryHead: head, Checkpoints: map[string]lineage.Checkpoint{cp.ID: cp}}
	dir := t.TempDir()
	err := runnerengine.PrepareHubStart(context.Background(), runnerengine.Options{DataDir: dir}, nil, &runner.ProtocolRunner{}, nil, "", state,
		lineage.Run{ID: "run", Runtime: lineage.Runtime{DeviceID: "B"}}, lineage.Snapshot{}, nil)
	if !errors.Is(err, lineage.ErrCheckpointLag) {
		t.Fatalf("remote start error = %v, want unavailable checkpoint", err)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 0 {
		t.Fatalf("blocked recovery prepared files: %v, %v", files, err)
	}
}
