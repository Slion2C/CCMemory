//go:build runnerintegration && (windows || linux)

package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/sessions/lineage"
)

func runStopTailFailure(t *testing.T, bins integrationBinaries) {
	f := newRunnerIntegration(t, bins, "claude")
	f.importA()
	f.startSession(f.session, f.a, "warmup")
	f.stopSession(f.session)
	f.startSession(f.session, f.a, "final-tail")
	history := f.a.wire.fault(t, "history.batch", "", true, true)
	checkpoint := f.a.wire.fault(t, "checkpoint.put", "", false, false)
	f.terminalInput(f.session, "FAKE_EXIT", false)
	history.wait(t)
	f.requireMessage(f.session, "FAKE_EXIT") // Hub committed before its ACK vanished
	history.open()
	checkpoint.wait(t)
	f.until("stop proven independently of checkpoint upload", func() bool { return f.view(f.session).State.Runs["final-tail"].State == "stopped" })
	v := f.requireLease(f.session, "observed", f.a.id)
	f.assertStopped(v, "final-tail")
	if v.State.Restorable || v.State.Runs["final-tail"].Evidence.FinalHistory != v.State.HistoryHead {
		t.Fatal("stop omitted the tail or advertised a stale checkpoint")
	}
	body, _ := json.Marshal(map[string]any{"action": "start", "deviceId": f.b.id, "requestId": "lagging-b", "workspaceMode": "bound", "workspacePath": f.b.cwd})
	code, raw := hubJSON(t, f.hub.addr, "POST", "/api/hub/sessions/"+f.session+"/commands", f.hub.cookie, string(body))
	if code == http.StatusOK {
		f.until("stale checkpoint rejected before activation", func() bool {
			r := f.view(f.session).State.Runs["lagging-b"]
			if r.Epoch != 0 {
				t.Fatal("stale checkpoint acquired execution")
			}
			return r.State == "not_started"
		})
	} else if code != http.StatusConflict {
		t.Fatalf("unexpected start result: %d %s", code, raw)
	}
	checkpoint.open()
	f.until("final checkpoint covers head after failed B attempt", func() bool {
		v := f.view(f.session)
		return v.State.Restorable && v.State.Checkpoints[v.State.RestorableCheckpoint].CoversThrough == v.State.HistoryHead
	})
	f.requireMessage(f.session, "FAKE_EXIT")
	f.startSession(f.session, f.b, "latest-b")
	f.assertNative(f.view(f.session), f.b, "FAKE_EXIT")
	f.stopSession(f.session)
}

func runPreparationFailures(t *testing.T, bins integrationBinaries) {
	for _, failure := range []string{"workspace", "restore_download", "process_creation"} {
		t.Run(failure, func(t *testing.T) {
			f := newRunnerIntegration(t, bins, "claude")
			f.importA()
			f.startSession(f.session, f.a, "source-a")
			f.input(f.session, "source-before-failure")
			before := f.stopSession(f.session)
			path := f.b.cwd
			var gate *wireFault
			switch failure {
			case "workspace":
				path = t.TempDir()
			case "restore_download":
				cp := before.State.Checkpoints[before.State.RestorableCheckpoint]
				gate = f.b.wire.fault(t, "", fmt.Sprintf("/api/hub/sessions/%s/objects/%s", f.session, cp.Manifest), false, true)
			case "process_creation":
				f.stopRunner(f.b)
				f.b.cfg.PairToken = ""
				f.b.cfg.WorkerExecutable = filepath.Join(t.TempDir(), "missing-worker")
				f.startRunner(f.b)
			}
			f.command(f.session, map[string]any{"action": "start", "deviceId": f.b.id, "requestId": "failed-b", "workspaceMode": "bound", "workspacePath": path})
			if gate != nil {
				gate.wait(t)
				if f.view(f.session).State.MaintenanceDeviceID != f.a.id {
					t.Fatal("preparation transferred maintenance")
				}
				gate.open()
			}
			f.until("B safely failed before activation", func() bool {
				r := f.view(f.session).State.Runs["failed-b"]
				if r.State == "running" {
					t.Fatal("fault failed to prevent B activation")
				}
				return r.State == "not_started" || r.State == "failed"
			})
			v := f.requireLease(f.session, "observed", f.a.id)
			r := v.State.Runs["failed-b"]
			if v.State.MaintenanceDeviceID != f.a.id || v.State.HistoryHead != before.State.HistoryHead || r.Epoch != 0 || r.Evidence != nil || r.Failure == nil || v.State.Reservation != nil {
				t.Fatalf("failed preparation changed authority or fabricated a stop: %+v", r)
			}
			f.fake("append", "claude", f.a.claudeHome, f.a.cwd, integrationNativeID, "a-still-maintains")
			f.until("A continues canonical upload", func() bool { return f.view(f.session).State.HistoryHead.Records > before.State.HistoryHead.Records })
			f.requireMessage(f.session, "a-still-maintains")
		})
	}
}

func runCheckpointBoundaries(t *testing.T, bins integrationBinaries) {
	f := newRunnerIntegration(t, bins, "claude")
	f.importA()
	f.fake("append-many", "claude", f.a.claudeHome, f.a.cwd, integrationNativeID, "prefix", "49")
	f.until("H100", func() bool { return f.view(f.session).State.HistoryHead.Records == 100 })
	f.startSession(f.session, f.a, "capture-100")
	v := f.stopSession(f.session)
	c100 := v.State.RestorableCheckpoint
	f.fake("append-many", "claude", f.a.claudeHome, f.a.cwd, integrationNativeID, "tail", "10")
	f.until("H120", func() bool { return f.view(f.session).State.HistoryHead.Records == 120 })
	h120 := f.view(f.session).State.HistoryHead
	f.command(f.session, map[string]any{"action": "start", "deviceId": f.b.id, "requestId": "lag-120", "workspaceMode": "bound", "workspacePath": f.b.cwd})
	f.until("checkpoint_lag", func() bool {
		r := f.view(f.session).State.Runs["lag-120"]
		if r.Epoch != 0 {
			t.Fatal("lagging checkpoint activated")
		}
		return r.State == "not_started" && r.Failure != nil && strings.Contains(r.Failure.Message, "checkpoint_lag")
	})
	var child lineage.State
	f.api("POST", "/api/hub/sessions/"+f.session+"/commands", map[string]any{"action": "fork", "requestId": "fork-c100", "checkpointId": c100}, &child)
	// ForkSession returns a session view; discover it through its provenance.
	var childID string
	f.until("fork starts exactly at C100", func() bool {
		for _, v := range f.views() {
			if v.State.Parent != nil && v.State.Parent.LineageID == f.session {
				childID = v.ID
				return v.State.HistoryHead.Records == 100
			}
		}
		return false
	})
	f.startSession(childID, f.b, "fork-100")
	f.input(childID, "child-only")
	f.stopSession(childID)
	if f.view(f.session).State.HistoryHead != h120 {
		t.Fatal("C100 fork truncated H120")
	}
	f.requireMessage(f.session, "tail-9")
	f.requireLease(f.session, "observed", f.a.id)
	gate := f.a.wire.fault(t, "checkpoint.put", "", false, false)
	f.command(f.session, map[string]any{"action": "checkpoint", "requestId": "capture-120"})
	var captured lineage.Request
	if err := json.Unmarshal(gate.wait(t), &captured); err != nil {
		t.Fatal(err)
	}
	if captured.Checkpoint.CoversThrough != h120 {
		t.Fatal("capture did not freeze H120")
	}
	f.fake("append", "claude", f.a.claudeHome, f.a.cwd, integrationNativeID, "after-capture")
	f.until("head advances while C120 waits", func() bool { return f.view(f.session).State.HistoryHead.Records == 122 })
	gate.open()
	f.until("C120 retained but not restorable", func() bool {
		v := f.view(f.session)
		_, ok := v.State.Checkpoints[captured.Checkpoint.ID]
		return ok && !v.State.Restorable
	})
	f.command(f.session, map[string]any{"action": "start", "deviceId": f.b.id, "requestId": "lag-after-capture", "workspaceMode": "bound", "workspacePath": f.b.cwd})
	f.until("stale capture cannot launch", func() bool {
		r := f.view(f.session).State.Runs["lag-after-capture"]
		if r.Epoch != 0 {
			t.Fatal("stale C120 activated")
		}
		return r.State == "not_started"
	})
	f.requireLease(f.session, "observed", f.a.id)
	// A C130 capture must flush its missing prefix before publishing itself.
	history := f.a.wire.fault(t, "history.batch", "", false, false)
	f.fake("append-many", "claude", f.a.claudeHome, f.a.cwd, integrationNativeID, "last", "4")
	history.wait(t)
	f.command(f.session, map[string]any{"action": "checkpoint", "requestId": "capture-130"})
	history.open()
	f.until("C130 and full canonical prefix", func() bool {
		v := f.view(f.session)
		return v.State.HistoryHead.Records == 130 && v.State.Restorable && v.State.Checkpoints[v.State.RestorableCheckpoint].CoversThrough == v.State.HistoryHead
	})
	f.requireMessage(f.session, "after-capture")
	f.requireMessage(f.session, "last-3")
}

func runActivationACKLoss(t *testing.T, bins integrationBinaries) {
	f := newRunnerIntegration(t, bins, "claude")
	f.importA()
	f.startSession(f.session, f.a, "source-a")
	before := f.stopSession(f.session)
	gate := f.b.wire.fault(t, "lease.activate", "", true, true)
	f.command(f.session, map[string]any{"action": "start", "deviceId": f.b.id, "requestId": "lost-ack-b", "workspaceMode": "bound", "workspacePath": f.b.cwd})
	gate.wait(t)
	v := f.requireLease(f.session, "managed", f.b.id)
	home := f.copy(v, f.b.id).HomeID
	if v.State.MaintenanceDeviceID != f.b.id || f.starts(home) != 1 {
		t.Fatal("activation commit missing or duplicated process")
	}
	gate.open()
	v = f.waitStopped(f.session)
	f.assertStopped(v, "lost-ack-b")
	f.requireLease(f.session, "observed", f.b.id)
	f.stopRunner(f.b)
	f.b.cfg.PairToken = ""
	f.startRunner(f.b)
	v = f.requireLease(f.session, "observed", f.b.id)
	if f.starts(home) != 1 || v.State.HistoryHead != before.State.HistoryHead || v.State.MaintenanceDeviceID != f.b.id {
		t.Fatal("ACK loss replayed start or rolled maintenance back")
	}
}
