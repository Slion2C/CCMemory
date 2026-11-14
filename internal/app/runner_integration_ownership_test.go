//go:build runnerintegration && (windows || linux)

package app

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/sessions/lineage"
)

func runMaintenanceAcrossReconnect(t *testing.T, bins integrationBinaries) {
	f := newRunnerIntegration(t, bins, "claude")
	f.importA()
	head := f.view(f.session).State.HistoryHead
	// Populate B's native copy without adding a message on either device.
	for _, step := range []struct {
		r  *integrationRunner
		id string
	}{{f.a, "seed-a"}, {f.b, "seed-b"}, {f.a, "last-a"}} {
		f.startSession(f.session, step.r, step.id)
		f.stopSession(f.session)
	}
	for _, pair := range [][2]*integrationRunner{{f.a, f.b}, {f.b, f.a}} {
		owner, other := pair[0], pair[1]
		if owner == f.b {
			f.startSession(f.session, owner, "last-b")
			f.stopSession(f.session)
		}
		f.requireLease(f.session, "observed", owner.id)
		if f.view(f.session).State.MaintenanceDeviceID != owner.id {
			t.Fatal("stopped run lost durable maintenance responsibility")
		}
		if f.view(f.session).State.HistoryHead != head {
			t.Fatal("fixture must keep A and B histories identical")
		}
		f.stopRunner(owner)
		f.until("owner offline", func() bool { return !f.device(owner.id).Online })
		// Force the other listener to reconnect and scan while the owner is
		// offline. Identical content must not grant maintenance responsibility.
		f.stopRunner(other)
		other.cfg.PairToken = ""
		f.startRunner(other)
		f.until("other listener online", func() bool { return f.device(other.id).Online })
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
			state := f.view(f.session).State
			if state.MaintenanceDeviceID != owner.id {
				t.Fatal("reconnect transferred maintenance without execution")
			}
			if l := state.Lease; l != nil && l.Runtime.DeviceID != owner.id {
				t.Fatalf("identical inactive copy took observation from %s: %+v", owner.name, l)
			}
			time.Sleep(50 * time.Millisecond)
		}
		owner.cfg.PairToken = ""
		f.startRunner(owner)
		f.requireLease(f.session, "observed", owner.id)
		if owner == f.a {
			f.command(f.session, map[string]any{"action": "start", "deviceId": f.b.id, "requestId": "failed-b", "workspaceMode": "bound", "workspacePath": t.TempDir()})
			f.until("B preparation fails", func() bool { return f.view(f.session).State.Runs["failed-b"].State == "not_started" })
			v := f.requireLease(f.session, "observed", f.a.id)
			if v.State.MaintenanceDeviceID != f.a.id {
				t.Fatal("failed B start transferred maintenance")
			}
		}
	}
	f.restartHub()
	v := f.requireLease(f.session, "observed", f.b.id)
	if v.State.MaintenanceDeviceID != f.b.id || v.State.HistoryHead != head || len(v.Branches) != 0 {
		t.Fatal("Hub restart lost maintenance or changed identical history")
	}
}

func runDivergenceFork(t *testing.T, bins integrationBinaries) {
	for _, mode := range []string{"observed", "managed"} {
		t.Run(mode, func(t *testing.T) {
			f := newRunnerIntegration(t, bins, "claude")
			f.importA()
			f.startSession(f.session, f.a, "seed-a")
			f.input(f.session, "shared-prefix")
			f.stopSession(f.session)
			f.startSession(f.session, f.b, "seed-b")
			f.input(f.session, "shared-from-b")
			f.stopSession(f.session)
			bCopy := f.copy(f.view(f.session), f.b.id)
			f.startSession(f.session, f.a, "owner-a")
			// Advance A beyond B's saved copy so B is a genuinely divergent
			// writer, rather than another observer of an identical head.
			f.input(f.session, "authoritative-a-"+mode)
			if mode == "observed" {
				f.stopSession(f.session)
			}
			original := f.requireLease(f.session, mode, f.a.id)
			marker := "divergent-b-" + mode
			// Restore uses the resolved workspace path for Claude's project
			// directory. Write into that copy even when TEMP uses an 8.3 alias.
			cwd, err := filepath.EvalSymlinks(f.b.cwd)
			if err != nil {
				t.Fatal(err)
			}
			f.fake("append", "claude", bCopy.HomeID, cwd, integrationNativeID, marker)
			var branch lineage.CheckpointBranchView
			f.until("B divergent upload appears as pending branch", func() bool {
				v := f.view(f.session)
				for _, b := range v.Branches {
					if b.DeviceID == f.b.id {
						branch = b
						return true
					}
				}
				return false
			})
			v := f.requireLease(f.session, mode, f.a.id)
			if v.State.HistoryHead != original.State.HistoryHead {
				t.Fatal("B overwrote authoritative history")
			}
			if len(f.views()) != 1 {
				t.Fatal("pending branch was prematurely shown as a session")
			}
			f.command(f.session, map[string]any{"action": "branch_checkpoint", "branchId": branch.ID})
			f.until("branch checkpoint covers its head", func() bool {
				for _, b := range f.view(f.session).Branches {
					if b.ID == branch.ID {
						branch = b
						return b.Checkpoint != nil && b.Checkpoint.CoversThrough == b.Head
					}
				}
				return false
			})
			// This is the UI's "create branch session" (fork) action. It promotes
			// the parked divergent stream instead of forking the parent's head.
			f.command(f.session, map[string]any{"action": "branch_promote", "branchId": branch.ID})
			child := f.view(branch.ID)
			if child.State.Parent == nil || !child.State.Parent.IsFork() || child.State.Parent.LineageID != f.session {
				t.Fatal("fork parent provenance missing")
			}
			f.requireMessage(branch.ID, marker)
			f.startSession(branch.ID, f.a, "fork-on-a")
			f.assertNative(f.view(branch.ID), f.a, marker)
			f.input(branch.ID, "fork-continued-on-a")
			f.assertNative(f.view(branch.ID), f.a, "fork-continued-on-a")
			if len(f.views()) != 2 {
				t.Fatal("fork must create exactly one visible session")
			}
			parent := f.requireLease(f.session, mode, f.a.id)
			if parent.State.HistoryHead != original.State.HistoryHead {
				t.Fatal("fork changed parent history")
			}
			f.stopSession(branch.ID)
			if mode == "managed" {
				f.stopSession(f.session)
			}
		})
	}
}

func runFormerOwnerFork(t *testing.T, bins integrationBinaries) {
	f := newRunnerIntegration(t, bins, "claude")
	f.importA()
	f.startSession(f.session, f.a, "source-a")
	gate := f.a.wire.fault(t, "history.batch", "", true, false)
	f.terminalInput(f.session, "shared-tail", false)
	var old lineage.Request
	if err := json.Unmarshal(gate.wait(t), &old); err != nil {
		t.Fatal(err)
	}
	gate.open()
	f.stopSession(f.session)
	f.startSession(f.session, f.b, "owner-b")
	f.input(f.session, "canonical-b")
	before := f.stopSession(f.session)
	// A fresh batch identity must not bypass fencing using an old claim.
	old.RequestID, old.BatchID = "old-epoch-replay", "old-epoch-replay"
	if code, body := f.protocol(f.a, old); code == 200 || !strings.Contains(string(body), "fenced") {
		t.Fatalf("old epoch accepted: %d %s", code, body)
	}
	send, _ := f.userAgent(f.a, f.a.claudeHome)
	send("local-after-b")
	var branch lineage.CheckpointBranchView
	f.until("former owner gets pending fork", func() bool {
		for _, b := range f.view(f.session).Branches {
			if b.DeviceID == f.a.id {
				branch = b
				return true
			}
		}
		return false
	})
	v := f.requireLease(f.session, "observed", f.b.id)
	if v.State.HistoryHead != before.State.HistoryHead || v.State.MaintenanceDeviceID != f.b.id {
		t.Fatal("A changed B's canonical history or maintenance")
	}
	f.command(f.session, map[string]any{"action": "branch_checkpoint", "branchId": branch.ID})
	f.until("fork sealed", func() bool {
		for _, b := range f.view(f.session).Branches {
			if b.ID == branch.ID {
				return b.Checkpoint != nil && b.Checkpoint.CoversThrough == b.Head
			}
		}
		return false
	})
	f.command(f.session, map[string]any{"action": "branch_promote", "branchId": branch.ID})
	f.requireMessage(branch.ID, "local-after-b")
	f.requireMessage(branch.ID, "shared-tail")
	f.requireMessage(f.session, "canonical-b")
	f.assertNative(f.view(branch.ID), f.a, "local-after-b")
	f.stopRunner(f.a)
	send("user-survives-runner-exit")
	if f.view(f.session).State.HistoryHead != before.State.HistoryHead {
		t.Fatal("user tail leaked into X0")
	}
}
