package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"agentrepo/internal/agents/claude"
	"agentrepo/internal/sessions/lineage"
)

func TestHubRequestsDiscoveryWhileListeningContinuesWithoutRescans(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	hub := start(t, ctx, Config{Kind: Hub, DataDir: t.TempDir(), Assets: testAssets(), AutoListen: true, HubConfig: HubConfig{AdminPassword: hubPassword}})
	defer func() { stop(); hub.wait(t) }()
	addr, cookie := hub.info.Addr, loginAdmin(t, hub.info.Addr)
	if status, _ := hubJSON(t, addr, "POST", "/api/hub/scan", "", `{}`); status != 401 {
		t.Fatalf("unauthenticated scan accepted: %d", status)
	}
	nativeHome, cwd := t.TempDir(), t.TempDir()
	write := func(id, text string, appendTo bool) {
		t.Helper()
		file := filepath.Join(nativeHome, "projects", claude.EncodeProjectDir(cwd), id+".jsonl")
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		flags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
		if appendTo {
			flags = os.O_APPEND | os.O_WRONLY
		}
		f, err := os.OpenFile(file, flags, 0600)
		if err != nil {
			t.Fatal(err)
		}
		err = json.NewEncoder(f).Encode(map[string]any{"type": "user", "sessionId": id, "cwd": cwd, "version": "2.1.316", "message": map[string]string{"role": "user", "content": text}})
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
	}
	first := "11111111-1111-4111-8111-111111111111"
	write(first, "selected native session", false)
	code, raw := hubJSON(t, addr, "POST", "/api/hub/devices/pairing-tokens", cookie, `{"deviceName":"discovery-runner","allowedRepos":["*"],"confirmAllRepos":true}`)
	var pairing struct{ Token string }
	if code != 200 || json.Unmarshal(raw, &pairing) != nil {
		t.Fatal("pairing failed")
	}
	runnerData := t.TempDir()
	runnerCtx, runnerStop := context.WithCancel(context.Background())
	runnerCfg := Config{Kind: Runner, DataDir: runnerData, RefreshInterval: 50 * time.Millisecond, AutoListen: true, AgentConfig: AgentConfig{ClaudeHome: nativeHome, ClaudeBin: filepath.Join(t.TempDir(), "missing"), CodexBin: filepath.Join(t.TempDir(), "missing")}, RunnerConfig: RunnerConfig{HubURL: "http://" + addr, PairToken: pairing.Token, DeviceName: "discovery-runner"}}
	rp := start(t, runnerCtx, runnerCfg)
	defer func() { runnerStop(); rp.wait(t) }()
	wait := func(name string, check func() bool) {
		t.Helper()
		until := time.Now().Add(15 * time.Second)
		for time.Now().Before(until) {
			if check() {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("timeout: %s", name)
	}
	inventory := func() lineage.Inventory {
		_, raw := hubJSON(t, addr, "GET", "/api/hub/candidates", cookie, "")
		var inv lineage.Inventory
		json.Unmarshal(raw, &inv)
		return inv
	}
	wait("initial Hub-requested scan", func() bool { return len(inventory().Candidates) == 1 })
	candidate := inventory().Candidates[0]
	write("22222222-2222-4222-8222-222222222222", "not discovered until requested", false)
	choice, _ := json.Marshal(map[string]any{"deviceId": candidate.DeviceID, "id": candidate.ID, "selected": true})
	code, raw = hubJSON(t, addr, "POST", "/api/hub/listening", cookie, string(choice))
	if code != 200 {
		t.Fatalf("import %d %s", code, raw)
	}
	json.Unmarshal(raw, &candidate)
	get := func() lineage.State {
		_, raw := hubJSON(t, addr, "GET", "/api/hub/protocol/lineages/"+candidate.LineageID, cookie, "")
		var s lineage.State
		json.Unmarshal(raw, &s)
		return s
	}
	wait("observer lease", func() bool {
		s := get()
		return s.Lease != nil && s.Lease.Mode == "observed" && s.HistoryHead.Records == 1
	})
	write(first, "appended while no directory refresh", true)
	wait("selected history still pushes", func() bool { return get().HistoryHead.Records == 2 })
	// Several normal ticks and the listening wakeup must not discover file 2.
	time.Sleep(250 * time.Millisecond)
	if n := len(inventory().Candidates); n != 1 {
		t.Fatalf("timer or execution wakeup rescanned directory: %d candidates", n)
	}
	scan, _ := json.Marshal(map[string]string{"deviceId": candidate.DeviceID})
	code, raw = hubJSON(t, addr, "POST", "/api/hub/scan", cookie, string(scan))
	if code != 200 {
		t.Fatalf("scan %d %s", code, raw)
	}
	wait("explicit Hub scan", func() bool { return len(inventory().Candidates) == 2 })
	if get().HistoryHead.Records != 2 {
		t.Fatal("rescan changed imported history")
	}
	runnerStop()
	rp.wait(t)
	write("33333333-3333-4333-8333-333333333333", "discovered on reconnection", false)
	runnerCtx, runnerStop = context.WithCancel(context.Background())
	defer runnerStop()
	runnerCfg.PairToken = ""
	rp = start(t, runnerCtx, runnerCfg)
	wait("Hub requests scan after reconnection", func() bool { return len(inventory().Candidates) == 3 })
	wait("listening restored after reconnection", func() bool {
		s := get()
		return s.Lease != nil && s.Lease.Mode == "observed" && s.HistoryHead.Records == 2
	})
}
