//go:build runnerintegration && (windows || linux)

package app

import (
	"strings"
	"testing"

	"agentrepo/internal/handoff"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

func runPairAndReconnect(t *testing.T, bins integrationBinaries) {
	f := newRunnerIntegration(t, bins, "claude")
	for _, r := range []*integrationRunner{f.a, f.b} {
		before := f.device(r.id)
		saved, err := runner.Load(r.data)
		if err != nil {
			t.Fatal(err)
		}
		f.stopRunner(r)
		f.until("device offline", func() bool { return !f.device(r.id).Online })
		r.cfg.PairToken = "" // reconnection must use its own persisted identity
		f.startRunner(r)
		f.until("new runtime, same device", func() bool { d := f.device(r.id); return d.Online && d.RuntimeID != before.RuntimeID })
		after, err := runner.Load(r.data)
		if err != nil {
			t.Fatal(err)
		}
		if after.DeviceID != saved.DeviceID || after.Token != saved.Token {
			t.Fatal("reconnect replaced device identity")
		}
	}
	if len(f.devices()) != 2 {
		t.Fatal("reconnect created duplicate devices")
	}
}

func runImportAndListen(t *testing.T, bins integrationBinaries) {
	f := newRunnerIntegration(t, bins, "claude")
	f.importA()
	head := f.view(f.session).State.HistoryHead
	f.fake("append", "claude", f.a.claudeHome, f.a.cwd, integrationNativeID, "listener-marker")
	f.until("listener uploads native append", func() bool { return f.view(f.session).State.HistoryHead.Records > head.Records })
	f.requireMessage(f.session, "listener-marker")
	f.requireLease(f.session, "observed", f.a.id)
	if len(f.views()) != 1 {
		t.Fatal("listener duplicated the Hub session")
	}
}

func runStartInputAndStop(t *testing.T, bins integrationBinaries) {
	f := newRunnerIntegration(t, bins, "claude")
	f.importA()
	f.startSession(f.session, f.a, "run-a")
	f.input(f.session, "managed-marker")
	f.stopSession(f.session)
	v := f.requireLease(f.session, "observed", f.a.id)
	f.assertNative(v, f.a, "managed-marker")
	f.assertStopped(v, "run-a")
}

func runNaturalExitAndResume(t *testing.T, bins integrationBinaries) {
	f := newRunnerIntegration(t, bins, "claude")
	f.importA()
	f.startSession(f.session, f.a, "run-a")
	f.input(f.session, "latest-checkpoint-marker")
	f.input(f.session, "FAKE_EXIT") // Agent exits itself; no Hub stop command
	v := f.waitStopped(f.session)
	f.assertStopped(v, "run-a")
	f.requireLease(f.session, "observed", f.a.id)
	checkpoint := v.State.RestorableCheckpoint
	f.startSession(f.session, f.b, "run-b")
	v = f.view(f.session)
	if f.copy(v, f.b.id).NativeKey != sessions.Key("claude", integrationNativeID) {
		t.Fatal("B started a different native session")
	}
	if v.State.Runs["run-b"].RestoreCheckpointID != checkpoint {
		t.Fatalf("B did not select latest checkpoint: %+v", v.State.Runs["run-b"])
	}
	f.assertNative(v, f.b, "latest-checkpoint-marker")
	f.input(f.session, "resumed-on-b")
	f.assertNative(f.view(f.session), f.b, "resumed-on-b")
	if len(f.views()) != 1 {
		t.Fatal("same-Agent resume created another session")
	}
	f.stopSession(f.session)
}

func runCrossAgentHandoff(t *testing.T, bins integrationBinaries) {
	f := newRunnerIntegration(t, bins, "codex")
	f.importA()
	f.startSession(f.session, f.a, "codex-a")
	f.input(f.session, "handoff-user-marker")
	var h handoff.Record
	f.api("POST", "/api/hub/handoffs", map[string]any{"sourceLineageId": f.session, "targetDeviceId": f.b.id, "targetCwd": f.b.cwd, "targetAgent": "claude", "requestId": "codex-to-claude"}, &h)
	f.until("summary ready for confirmation", func() bool {
		f.api("GET", "/api/hub/handoffs/"+h.ID, nil, &h)
		if h.Status == "failed" {
			t.Fatalf("handoff failed: %+v", h)
		}
		return h.Status == "summary_ready"
	})
	if len(f.views()) != 1 {
		t.Fatal("target created before summary confirmation")
	}
	f.assertStopped(f.view(f.session), "codex-a")
	var summary struct {
		Body string `json:"body"`
	}
	f.api("GET", "/api/hub/handoffs/"+h.ID+"/summary", nil, &summary)
	if !strings.Contains(summary.Body, "handoff-user-marker") {
		t.Fatal("source summary lost user message")
	}
	f.api("POST", "/api/hub/handoffs/"+h.ID, map[string]string{"action": "confirm"}, &h)
	f.until("Claude target created and bound", func() bool {
		f.api("GET", "/api/hub/handoffs/"+h.ID, nil, &h)
		if h.Status == "failed" {
			t.Fatalf("target creation failed: %+v", h)
		}
		return h.Status == "ready"
	})
	var target lineage.SessionView
	for _, v := range f.views() {
		if v.ID != f.session {
			target = v
		}
	}
	if target.ID == "" || target.Agent != "claude" || target.State.Parent == nil || target.State.Parent.Kind != "handoff" || target.State.Parent.LineageID != f.session {
		t.Fatalf("invalid target lineage: %+v", target)
	}
	if len(f.views()) != 2 || len(f.view(f.session).Branches) != 0 {
		t.Fatal("handoff was treated as checkpoint fork")
	}
	f.assertNative(target, f.b, "handoff-user-marker")
	messages := f.messages(target.ID)
	if len(messages) == 0 || messages[0].Role != "user" || !strings.HasPrefix(messages[0].Text, strings.TrimSpace(summary.Body)) {
		t.Fatal("target first message is not the confirmed summary with provenance")
	}
	for _, provenance := range []string{f.session, "源 Agent：codex", "交接 ID：" + h.ID} {
		if !strings.Contains(messages[0].Text, provenance) {
			t.Fatalf("target first message lacks provenance %q", provenance)
		}
	}
	if target.State.Parent.Head != f.view(f.session).State.HistoryHead {
		t.Fatal("handoff parent does not identify the stopped source head")
	}
	f.startSession(target.ID, f.b, "claude-b")
	f.input(target.ID, "claude-continued-on-b")
	f.assertNative(f.view(target.ID), f.b, "claude-continued-on-b")
	f.stopSession(target.ID)
}
