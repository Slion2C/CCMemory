//go:build windows

package app

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"agentrepo/internal/agents"
	"agentrepo/internal/agents/claude"
	"agentrepo/internal/sessions"
	"agentrepo/internal/storage/gitmeta"
	"agentrepo/internal/storage/sessionfs"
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
	scanner := sessionfs.WorkspaceScanner{Catalog: sessionfs.New([]sessions.Root{{Agent: "claude", Home: home}}, agents.Transcripts()...), Enrich: gitmeta.Enrich}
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
}
