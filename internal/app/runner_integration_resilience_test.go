//go:build runnerintegration && (windows || linux)

package app

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/runner"
	"agentrepo/internal/sessions/lineage"
)

func runOfflineStopReplay(t *testing.T, bins integrationBinaries) {
	f := newRunnerIntegration(t, bins, "claude")
	f.importA()
	f.startSession(f.session, f.a, "offline-a")
	f.input(f.session, "before-offline-stop")
	f.a.wire.outage(true)
	f.a.cancel()
	f.a.cancel = nil
	// Network reporting may fail; local process-tree proof must still persist.
	err := f.a.process.errWithin(t, 45*time.Second)
	if err != nil && strings.Contains(err.Error(), "local shutdown remains unconfirmed") {
		t.Fatal(err)
	}
	r := f.receipt(f.a, "offline-a")
	if r.Evidence == nil || r.Evidence.ActiveProcesses == nil || *r.Evidence.ActiveProcesses != 0 {
		t.Fatal("offline shutdown did not persist stop proof")
	}
	if f.view(f.session).State.Runs["offline-a"].State == "stopped" {
		t.Fatal("Hub invented stop proof while offline")
	}
	f.a.wire.outage(false)
	f.a.cfg.PairToken = ""
	f.startRunner(f.a)
	f.until("durable stop replayed", func() bool { return f.view(f.session).State.Runs["offline-a"].State == "stopped" })
	f.requireLease(f.session, "observed", f.a.id)
	// A new runtime may need to recapture under its fresh observed epoch.
	f.command(f.session, map[string]any{"action": "checkpoint", "requestId": "after-restart"})
	f.until("restart checkpoint ready", func() bool { return f.view(f.session).State.Restorable })
	if f.starts(f.a.claudeHome) != 1 {
		t.Fatal("restart replayed launch")
	}
	r = f.receipt(f.a, "offline-a") // replay may fill final history/checkpoint fields
	f.startSession(f.session, f.b, "new-b")
	f.input(f.session, "new-b-head")
	before := f.view(f.session)
	q := lineage.Request{Version: lineage.Version, Action: "archive.stale", RequestID: "late-stop-a", LineageID: f.session, Runtime: r.Run.Runtime, RunID: r.Run.ID, Copy: r.Copy, Claim: r.Claim, Evidence: r.Evidence}
	for i := 0; i < 2; i++ {
		// Already accepted evidence cannot be replaced under a new request
		// identity. This late duplicate is rejected without touching B.
		if code, body := f.protocol(f.a, q); code != 409 || !strings.Contains(string(body), "protocol_conflict") {
			t.Fatalf("late evidence replay: %d %s", code, body)
		}
	}
	after := f.requireLease(f.session, "managed", f.b.id)
	if after.State.HistoryHead != before.State.HistoryHead || after.State.Lease.Claim != before.State.Lease.Claim || after.State.MaintenanceDeviceID != f.b.id {
		t.Fatal("late A evidence changed B")
	}
	f.stopSession(f.session)
}

func runHubOutage(t *testing.T, bins integrationBinaries) {
	f := newRunnerIntegration(t, bins, "claude")
	f.importA()
	f.startSession(f.session, f.a, "offline-live")
	f.terminalInput(f.session, "FAKE_WAIT:offline-generated", false)
	before := f.view(f.session)
	f.a.wire.outage(true)
	t.Cleanup(func() { f.a.wire.outage(false) })
	if err := os.WriteFile(filepath.Join(f.a.claudeHome, "release-offline-generated"), []byte("go"), 0600); err != nil {
		t.Fatal(err)
	}
	f.until("Agent writes while Hub is unreachable", func() bool {
		raw, _ := os.ReadFile(filepath.Join(f.a.claudeHome, "fake-events.jsonl"))
		return strings.Contains(string(raw), "offline-generated")
	})
	select {
	case err := <-f.a.process.err:
		t.Fatalf("Runner exited on outage: %v", err)
	default:
	}
	v := f.view(f.session)
	if v.State.Runs["offline-live"].State == "stopped" || v.State.HistoryHead != before.State.HistoryHead {
		t.Fatal("offline work falsely acknowledged by Hub")
	}
	f.a.wire.outage(false)
	f.until("offline history reaches Hub", func() bool { return f.view(f.session).State.HistoryHead.Records > before.State.HistoryHead.Records })
	f.requireMessage(f.session, "offline-generated")
	v = f.requireLease(f.session, "managed", f.a.id)
	if len(v.Branches) != 0 || f.starts(f.a.claudeHome) != 1 {
		t.Fatal("temporary outage forked or relaunched session")
	}
	f.input(f.session, "after-reconnect")
	f.stopSession(f.session)
}

func runLateFirstEvidence(t *testing.T, bins integrationBinaries) {
	f := newRunnerIntegration(t, bins, "claude")
	f.importA()
	f.startSession(f.session, f.a, "warmup-a")
	f.stopSession(f.session)
	f.startSession(f.session, f.a, "late-a")
	old := f.view(f.session).State.Runs["late-a"].Runtime
	f.a.wire.outage(true)
	f.a.cancel()
	f.a.cancel = nil
	if err := f.a.process.errWithin(t, 45*time.Second); err != nil {
		t.Fatal(err)
	}
	r := f.receipt(f.a, "late-a")
	if r.Evidence == nil || f.view(f.session).State.Runs["late-a"].Evidence != nil {
		t.Fatal("stop proof was not retained exclusively on A")
	}
	next := old
	next.ID = "explicit-late-proof-recovery"
	tuple := lineage.RuntimeReplacement{OldRuntime: old, NewRuntime: next}
	code, raw := f.protocol(f.a, lineage.Request{Version: lineage.Version, Action: "runtime.replacement.request", RequestID: "late-recovery", Replacement: &tuple})
	if code != 200 {
		t.Fatalf("replacement request: %d %s", code, raw)
	}
	var result lineage.Result
	if err := json.Unmarshal(raw, &result); err != nil || result.Replacement == nil {
		t.Fatal("missing replacement challenge")
	}
	tuple.ID = result.Replacement.ID
	f.api("POST", "/api/hub/protocol/actions", lineage.Request{Version: lineage.Version, Action: "runtime.replacement.confirm", RequestID: "late-confirm", Replacement: &tuple}, nil)
	f.command(f.session, map[string]any{"action": "start", "deviceId": f.b.id, "requestId": "new-b", "workspaceMode": "bound", "workspacePath": f.b.cwd, "recoveryConfirmed": true})
	f.until("confirmed B takes over without A proof", func() bool {
		r := f.view(f.session).State.Runs["new-b"]
		if r.Failure != nil {
			t.Fatalf("recovery failed: %+v", r.Failure)
		}
		return r.State == "running"
	})
	f.input(f.session, "b-before-late-proof")
	before := f.requireLease(f.session, "managed", f.b.id)
	if before.State.Runs["late-a"].State != "stop_unknown" {
		t.Fatal("B takeover fabricated source proof")
	}
	q := lineage.Request{Version: lineage.Version, Action: "archive.stale", RequestID: "first-late-proof", LineageID: f.session, Runtime: r.Run.Runtime, RunID: r.Run.ID, Copy: r.Copy, Claim: r.Claim, Evidence: r.Evidence}
	for i := 0; i < 2; i++ {
		if code, raw := f.protocol(f.a, q); code != 200 {
			t.Fatalf("first late proof/replay: %d %s", code, raw)
		}
	}
	after := f.requireLease(f.session, "managed", f.b.id)
	if after.State.Runs["late-a"].State != "stopped" || after.State.Lease.Claim != before.State.Lease.Claim || after.State.HistoryHead != before.State.HistoryHead || after.State.MaintenanceDeviceID != f.b.id {
		t.Fatal("late source proof changed target authority or history")
	}
	f.stopSession(f.session)
}

func runInputCrashBoundaries(t *testing.T, bins integrationBinaries) {
	for _, delivered := range []bool{false, true} {
		name := "before_pty_write"
		if delivered {
			name = "after_pty_write"
		}
		t.Run(name, func(t *testing.T) {
			f := newRunnerIntegration(t, bins, "claude")
			f.importA()
			for _, step := range []struct {
				r  *integrationRunner
				id string
			}{{f.a, "seed-a"}, {f.b, "seed-b"}} {
				f.startSession(f.session, step.r, step.id)
				f.stopSession(f.session)
			}
			bHome := f.copy(f.view(f.session), f.b.id).HomeID
			oldRuntime := f.device(f.a.id).RuntimeID
			f.stopRunner(f.a)
			// Use a separate production Runner process so Kill is a real crash,
			// bypassing shutdown handlers and stop-evidence generation.
			cmd := exec.Command(bins.worker, "runner", "--data-dir", f.a.data, "--hub-url", f.a.wire.server.URL, "--claude-home", f.a.claudeHome, "--codex-home", f.a.codexHome, "--claude-bin", bins.claude, "--codex-bin", bins.codex, "--delta-interval", "0")
			log, err := os.Create(filepath.Join(t.TempDir(), "runner.log"))
			if err != nil {
				t.Fatal(err)
			}
			defer log.Close()
			cmd.Stdout, cmd.Stderr = log, log
			if err = cmd.Start(); err != nil {
				t.Fatal(err)
			}
			dead := false
			kill := func() {
				if !dead {
					dead = true
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			}
			t.Cleanup(kill)
			f.until("subprocess Runner online", func() bool { d := f.device(f.a.id); return d.Online && d.RuntimeID != oldRuntime })
			// Online control registration precedes protocol runtime registration.
			f.until("subprocess protocol runtime ready", func() bool {
				identity, _ := runner.Load(f.a.data)
				req, _ := http.NewRequest("GET", f.a.wire.server.URL+"/api/hub/protocol/snapshot", nil)
				req.Header.Set("Authorization", "Bearer "+identity.Token)
				res, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
				if err != nil {
					return false
				}
				defer res.Body.Close()
				var snap lineage.Snapshot
				return json.NewDecoder(res.Body).Decode(&snap) == nil && snap.Runtime.ID == f.device(f.a.id).RuntimeID
			})
			f.startSession(f.session, f.a, "crash-a")
			before := f.view(f.session)
			aHome := f.copy(before, f.a.id).HomeID
			action, after := "reserve_input", true
			if delivered {
				action, after = "ack_input", false
			}
			gate := f.a.wire.fault(t, action, "", after, true)
			f.api("POST", "/api/hub/executions/"+f.session, map[string]any{"action": "queue_input", "inputId": "uncertain-input", "inputText": "uncertain-marker\r"}, nil)
			gate.wait(t)
			want := 0
			if delivered {
				want = 1
			}
			if delivered {
				f.until("PTY delivered exactly once", func() bool { return f.inputAttempts(aHome, "uncertain-marker") == 1 })
			}
			e := f.execution()
			if len(e.Inputs) != 1 || e.Inputs[0].State != "sending" || e.Inputs[0].RunID != "crash-a" {
				t.Fatalf("dispatch intent not bound: %+v", e.Inputs)
			}
			kill()
			gate.open()
			if f.receipt(f.a, "crash-a").Evidence != nil {
				t.Fatal("crash fabricated a stop proof")
			}
			// Explicit administrator recovery fences the crashed generation.
			old := before.State.Runs["crash-a"].Runtime
			next := old
			next.ID = "confirmed-crash-replacement"
			tuple := lineage.RuntimeReplacement{OldRuntime: old, NewRuntime: next}
			code, raw := f.protocol(f.a, lineage.Request{Version: lineage.Version, Action: "runtime.replacement.request", RequestID: "crash-replacement", Replacement: &tuple})
			if code != 200 {
				t.Fatalf("replacement request: %d %s", code, raw)
			}
			var result lineage.Result
			if err = json.Unmarshal(raw, &result); err != nil || result.Replacement == nil {
				t.Fatal("replacement response missing")
			}
			tuple.ID = result.Replacement.ID
			f.api("POST", "/api/hub/protocol/actions", lineage.Request{Version: lineage.Version, Action: "runtime.replacement.confirm", RequestID: "confirm-crash", Replacement: &tuple}, nil)
			if f.view(f.session).State.Runs["crash-a"].State != "stop_unknown" {
				t.Fatal("crash should remain stop_unknown")
			}
			if f.starts(bHome) != 1 {
				t.Fatal("crash automatically launched B")
			}
			f.command(f.session, map[string]any{"action": "start", "deviceId": f.b.id, "requestId": "confirmed-b", "workspaceMode": "bound", "workspacePath": f.b.cwd, "recoveryConfirmed": true})
			f.until("explicit B recovery running", func() bool {
				r := f.view(f.session).State.Runs["confirmed-b"]
				if r.State == "not_started" || r.State == "failed" {
					t.Fatalf("explicit recovery failed: %+v", r.Failure)
				}
				return r.State == "running"
			})
			f.input(f.session, "b-independent-input")
			f.a.cfg.PairToken = ""
			f.startRunner(f.a)
			if f.inputAttempts(aHome, "uncertain-marker") != want || f.inputAttempts(bHome, "uncertain-marker") != 0 {
				t.Fatal("uncertain input duplicated or retargeted")
			}
			e = f.execution()
			if len(e.Inputs) != 1 || e.Inputs[0].ID != "uncertain-input" || e.Inputs[0].RunID != "crash-a" || e.Inputs[0].State != "sending" {
				t.Fatalf("transcript/delivery was mistaken for completion: %+v", e.Inputs)
			}
			f.stopSession(f.session)
		})
	}
}
