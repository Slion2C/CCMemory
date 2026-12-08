//go:build runnerintegration && (windows || linux)

package app

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/sessions/lineage"
)

// TestOnDemandSyncAndCrossRunnerTakeover verifies the default mode
// (AutoListen=false):
//  1. Importing a discovered session syncs its history once and releases the
//     observed lease (no continuous background listening).
//  2. Local file growth is NOT auto-uploaded until an explicit "sync" command
//     runs, which syncs the new records and releases the temporary lease.
//  3. Requesting a checkpoint on an unleased stopped session auto-syncs the
//     latest local history, saves the checkpoint, and releases the lease.
//  4. Starting and stopping a managed session on Runner A syncs final history
//     and checkpoint and releases the observed lease so Runner B can directly
//     take over the session.
func TestOnDemandSyncAndCrossRunnerTakeover(t *testing.T) {
	b := buildIntegrationBinaries(t)
	f := newRunnerIntegrationMode(t, b, claude.Agent, false)

	// 1. Import discovered session -> one-shot sync -> lease released.
	var inv lineage.Inventory
	f.until("runner A candidate discovered", func() bool {
		f.api("GET", "/api/hub/candidates", nil, &inv)
		return len(inv.Candidates) == 1 && !inv.AutoListen
	})
	cand := inv.Candidates[0]
	var selected lineage.Listening
	f.api("POST", "/api/hub/listening", map[string]any{
		"deviceId": cand.DeviceID, "id": cand.ID, "selected": true,
	}, &selected)
	if selected.Selected {
		t.Fatalf("AutoListen=false import must not mark candidate Selected=true: %+v", selected)
	}
	f.session = selected.LineageID

	f.until("initial import synced and observed lease released", func() bool {
		v := f.view(f.session)
		return v.State.HistoryHead.Records == 2 && v.State.SyncRequest == nil && v.State.Lease == nil
	})

	// 2. Append a new local record on Runner A. Because AutoListen is off, Hub
	// must NOT auto-upload it while idle.
	nativeFile := filepath.Join(f.a.claudeHome, "projects", claude.EncodeProjectDir(f.a.cwd), integrationNativeID+".jsonl")
	appendLine := func(text string) {
		t.Helper()
		file, err := os.OpenFile(nativeFile, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		err = json.NewEncoder(file).Encode(map[string]any{
			"type": "user", "sessionId": integrationNativeID, "cwd": f.a.cwd,
			"version": "2.1.316", "message": map[string]string{"role": "user", "content": text},
		})
		file.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	appendLine("local-append-before-manual-sync")
	time.Sleep(500 * time.Millisecond)
	if v := f.view(f.session); v.State.HistoryHead.Records != 2 || v.State.Lease != nil {
		t.Fatalf("AutoListen=false unexpectedly synced or held lease while idle: %+v", v.State)
	}

	// Explicit on-demand sync pulls the new record and releases the lease.
	f.command(f.session, map[string]any{
		"action": "sync", "requestId": "sync-manual-1",
	})
	f.until("manual sync uploaded record 3 and released lease", func() bool {
		v := f.view(f.session)
		return v.State.HistoryHead.Records == 3 && v.State.SyncRequest == nil && v.State.Lease == nil
	})

	// 3. Append another local record, then save a manual checkpoint on the
	// unleased stopped session -> must auto-sync record 4, save checkpoint,
	// and release the temporary observed lease.
	appendLine("local-append-before-checkpoint")
	f.command(f.session, map[string]any{
		"action": "checkpoint", "requestId": "cp-ondemand-1",
	})
	f.until("manual checkpoint auto-synced record 4 and released lease", func() bool {
		v := f.view(f.session)
		return v.State.HistoryHead.Records == 4 &&
			v.State.CheckpointRequest == nil &&
			v.State.RestorableCheckpoint != "" &&
			v.State.Lease == nil
	})

	// 4. Start on Runner A, stop on Runner A -> final history & checkpoint
	// synced and lease released -> Runner B directly takes over.
	f.startSession(f.session, f.a, "run-ondemand-a")
	f.requireLease(f.session, "managed", f.a.id)
	f.input(f.session, "runner-a-turn")
	f.requireMessage(f.session, "runner-a-turn")
	f.stopSession(f.session)
	f.until("runner A stopped, synced checkpoint, and released observed lease", func() bool {
		v := f.view(f.session)
		r := v.State.Runs[v.State.CurrentRun]
		return r.State == "stopped" && r.Evidence != nil && v.State.RestorableCheckpoint != "" && v.State.Lease == nil
	})

	// Runner B directly takes over the stopped session without waiting for any
	// lease expiry or manual unlock.
	f.startSession(f.session, f.b, "run-ondemand-b")
	f.requireLease(f.session, "managed", f.b.id)
	f.input(f.session, "runner-b-takeover")
	f.requireMessage(f.session, "runner-b-takeover")
	f.stopSession(f.session)
	f.until("runner B stopped and released lease", func() bool {
		v := f.view(f.session)
		r := v.State.Runs[v.State.CurrentRun]
		return r.State == "stopped" && v.State.Lease == nil
	})
}
