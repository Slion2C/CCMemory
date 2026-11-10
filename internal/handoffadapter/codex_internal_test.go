package handoffadapter

import (
	"context"
	"strings"
	"testing"
	"time"

	"agentrepo/internal/agents/codex/appserver"
)

type fakeCodexSummaryClient struct {
	req    appserver.ResumeTurnRequest
	result appserver.ResumeTurnResult
	err    error
}

func (f *fakeCodexSummaryClient) Probe(context.Context, string) (appserver.Capabilities, error) {
	return appserver.Capabilities{Version: "0.166.0"}, nil
}

func (f *fakeCodexSummaryClient) ResumeTurn(_ context.Context, req appserver.ResumeTurnRequest) (appserver.ResumeTurnResult, error) {
	f.req = req
	return f.result, f.err
}

func TestCodexSourceRunSummaryTurnUsesSkillAndTimeout(t *testing.T) {
	fake := &fakeCodexSummaryClient{result: appserver.ResumeTurnResult{Text: "body"}}
	native := &codexSourceNative{codexNative{cfg: CodexConfig{
		NewSummaryClient: func(string) (CodexSummaryClient, error) { return fake, nil },
	}}}
	body, err := native.RunSummaryTurn(context.Background(), SummaryTurn{
		Home: "/isolated", CWD: "/work", SessionID: "thread-1",
		Skill: []byte("# 摘要技能"), Timeout: 2 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	if body != "body" {
		t.Fatalf("body = %q", body)
	}
	if fake.req.ThreadID != "thread-1" || fake.req.CWD != "/work" {
		t.Fatalf("request = %+v", fake.req)
	}
	if !strings.Contains(fake.req.Message, "摘要技能") || !strings.Contains(fake.req.Message, "六段结构") {
		t.Fatalf("skill missing from prompt: %s", fake.req.Message)
	}
	if fake.req.TurnTimeout != 2*time.Minute {
		t.Fatalf("timeout = %v", fake.req.TurnTimeout)
	}
}
