//go:build windows

package app

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"agentrepo/internal/agentcatalog"
	"agentrepo/internal/agents/claude"
	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/storage/gitmeta"
	"agentrepo/internal/storage/sessionfs"
	"agentrepo/internal/terminal"
	"agentrepo/internal/transport/hubclient"
)

func TestManagedRunnerWorkerStopsAndCanReturnToSameNativeSession(t *testing.T) {
	dir := t.TempDir()
	home := t.TempDir()
	cwd := t.TempDir()
	workerBin := filepath.Join(dir, "agentrepo.exe")
	build := exec.Command("go", "build", "-o", workerBin, "./cmd/agentrepo")
	build.Dir = filepath.Join("..", "..")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("worker build: %v %s", err, out)
	}
	fakeSource := filepath.Join(dir, "fake.go")
	// The Agent's descendant shares the supervised job and deliberately outlives
	// terminal input. No credentials, actual Agent, or model is involved.
	source := `package main
import("os";"os/exec";"time")
func main(){if len(os.Args)>1 && os.Args[1]=="child" {time.Sleep(time.Minute);return};c:=exec.Command(os.Args[0],"child");if c.Start()!=nil{os.Exit(2)};time.Sleep(time.Minute)}
`
	if err := os.WriteFile(fakeSource, []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	fakeBin := filepath.Join(dir, "fake.exe")
	build = exec.Command("go", "build", "-o", fakeBin, fakeSource)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("fake build: %v %s", err, out)
	}
	file := filepath.Join(home, "projects", claude.EncodeProjectDir(cwd), nativeID+".jsonl")
	os.MkdirAll(filepath.Dir(file), 0700)
	encodedCWD, _ := json.Marshal(cwd)
	writeJSONLine := `{"type":"user","sessionId":"` + nativeID + `","cwd":` + string(encodedCWD) + `,"version":"2.1.316","message":{"role":"user","content":"hello"}}` + "\n"
	if err := os.WriteFile(file, []byte(writeJSONLine), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := Config{DataDir: dir, AgentConfig: AgentConfig{ClaudeHome: home, ClaudeBin: fakeBin}}
	scanner := sessionfs.WorkspaceScanner{Catalog: sessionfs.New([]sessions.Root{{Agent: "claude", Home: home}}, agentcatalog.Default().Transcripts()...), Enrich: gitmeta.Enrich}
	x, err := runnerExecutor(cfg, scanner, &hubclient.ControlClient{}, workerBin)
	if err != nil {
		t.Fatal(err)
	}
	run := sessions.RunView{ID: "run-a", DeviceID: "device-a", RuntimeID: "runtime-a", NativeKey: sessions.Key("claude", nativeID)}
	for i := 0; i < 2; i++ {
		p, err := x.Start(context.Background(), run)
		if err != nil {
			t.Fatal(err)
		}
		func() {
			defer p.Close()
			if err := p.Pause(context.Background()); err != nil {
				t.Fatal(err)
			}
			if err := p.Stop(context.Background()); err != nil {
				t.Fatal(err)
			}
			if err := p.Stop(context.Background()); err != nil {
				t.Fatal(err)
			}
		}()
	}

	// A promoted branch retains the native UUID but restores into its own home.
	// Exercise the real Runner -> Manager -> Worker -> Agent process chain while
	// both logical sessions share their project workspace.
	forkHome := t.TempDir()
	forkFile := filepath.Join(forkHome, "projects", claude.EncodeProjectDir(cwd), nativeID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(forkFile), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(forkFile, []byte(writeJSONLine), 0600); err != nil {
		t.Fatal(err)
	}
	run.Agent, run.Home, run.CWD = "claude", home, cwd
	start := func(view sessions.RunView) runner.ManagedProcess {
		t.Helper()
		p, err := x.Start(context.Background(), view)
		if err != nil {
			t.Fatalf("start %s: %v", view.ID, err)
		}
		t.Cleanup(func() {
			if err := p.Stop(context.Background()); err != nil {
				t.Errorf("cleanup %s: %v", view.ID, err)
			}
			p.Close()
		})
		return p
	}
	original := start(run)
	forkRun := run
	forkRun.ID, forkRun.Home = "run-fork", forkHome
	fork := start(forkRun)
	for _, view := range []sessions.RunView{run, forkRun} {
		duplicate, err := x.Start(context.Background(), view)
		if err == nil {
			duplicate.Stop(context.Background())
			duplicate.Close()
			t.Fatalf("duplicate native copy %s was started", view.ID)
		}
	}
	manager, err := terminal.New(dir, claude.Transcript{})
	if err != nil {
		t.Fatal(err)
	}
	running := func() int {
		count := 0
		for _, state := range manager.States() {
			if state.Status == terminal.StatusRunning {
				count++
			}
		}
		return count
	}
	if n := running(); n != 2 {
		t.Fatalf("independent native copies running = %d, want 2", n)
	}
	if err := fork.Stop(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := running(); n != 1 {
		t.Fatalf("stopping fork disturbed original: running = %d", n)
	}
	if err := original.Pause(context.Background()); err != nil {
		t.Fatalf("original terminal is no longer reachable: %v", err)
	}
}
