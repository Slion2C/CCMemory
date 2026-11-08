package appserver

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

// TestRealCodexAppServerCreate is an opt-in protocol check against the
// installed Codex CLI. It uses an isolated temporary CODEX_HOME, so it never
// reads the user's credentials and never depends on a login; an unauthenticated
// turn may be interrupted, which this test treats as the recoverable-timeout
// path. It never submits a prompt to the real model if the temporary home has
// no auth configured.
func TestRealCodexAppServerCreate(t *testing.T) {
	if os.Getenv("AGENTREPO_REAL_CODEX_APP_SERVER") != "1" {
		t.Skip("set AGENTREPO_REAL_CODEX_APP_SERVER=1 to run against the installed codex")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	home := t.TempDir()
	work := t.TempDir()
	env := append(os.Environ(), "CODEX_SQLITE_HOME="+t.TempDir())
	client, err := New(Config{
		Binary:       os.Getenv("AGENTREPO_CODEX_BIN"),
		Home:         home,
		Env:          env,
		TurnTimeout:  8 * time.Second,
		CloseTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}

	caps, err := client.Probe(ctx, work)
	if err != nil {
		if errors.Is(err, ErrUnsupported) {
			t.Skipf("installed codex is outside the verified app-server range: %v", err)
		}
		t.Fatalf("Probe 失败：%v", err)
	}
	t.Logf("capabilities: version=%s platform=%s methods=%v", caps.Version, caps.Platform, caps.Methods)

	result, err := client.Create(ctx, CreateRequest{
		CWD:     work,
		Message: "AgentRepo 跨 Agent 交接真实探针：请仅回复“已收到”，不要执行任何任务。",
	})
	if err != nil {
		t.Fatalf("Create 失败：%v", err)
	}
	if result.ThreadID == "" {
		t.Fatal("缺少线程 ID")
	}
	if !result.Recovered {
		t.Fatal("resume 未确认注入消息")
	}
	if result.NativePath == "" {
		t.Fatal("缺少原生记录路径")
	}
	t.Logf("created thread=%s path=%s turnStatus=%s firstCompleted=%t",
		result.ThreadID, result.NativePath, result.TurnStatus, result.FirstTurnCompleted)
}
