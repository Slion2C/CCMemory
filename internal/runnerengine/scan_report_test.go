package runnerengine

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/runner"
	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
)

type fakeListeningSource struct {
	items []sessions.Session
}

func (f fakeListeningSource) Snapshot(context.Context, string) ([]sessions.Session, []sessions.RepoWorkspace, error) {
	return f.items, nil, nil
}

type fakeListeningTransport struct {
	snapshot lineage.Snapshot
	got      []lineage.Listening
	runtime  lineage.Runtime
}

func (f *fakeListeningTransport) ProtocolSnapshot(context.Context, string) (lineage.Snapshot, error) {
	return f.snapshot, nil
}

func (f *fakeListeningTransport) ListeningInventory(_ context.Context, _ string, in []lineage.Listening, rt lineage.Runtime) (lineage.Inventory, error) {
	f.got = in
	f.runtime = rt
	return lineage.Inventory{}, nil
}

func TestReportListeningInventoryIncludesScannedSession(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "sessions", "rollout.jsonl")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	id := "01a1c082-abd5-7e13-be74-ea39185dddd5"
	item := sessions.Session{
		Key: sessions.Key("codex", id), ID: id, Agent: "codex",
		Title: "回复收到", CWD: "C:/Users/35009", Home: home, File: file,
	}
	candidate, err := runner.CandidateID("dev-1", item)
	if err != nil {
		t.Fatal(err)
	}
	rt := lineage.Runtime{DeviceID: "dev-1", ID: "rt-1", Generation: 1, MachineID: "dev-1"}
	transport := &fakeListeningTransport{snapshot: lineage.Snapshot{Runtime: rt, Copies: []lineage.Copy{{
		ID: candidate, DeviceID: "dev-1", LineageID: "lin-1", NativeKey: item.Key,
	}}}}

	if err := ReportListeningInventory(context.Background(), fakeListeningSource{items: []sessions.Session{item}}, transport, "token", rt); err != nil {
		t.Fatal(err)
	}
	if len(transport.got) != 1 {
		t.Fatalf("listening rows = %+v", transport.got)
	}
	if transport.got[0].NativeKey != item.Key || transport.got[0].CWD != item.CWD ||
		transport.got[0].RepoKey != item.RepoKey || transport.got[0].CopyID != candidate {
		t.Fatalf("row = %+v", transport.got[0])
	}
	if transport.runtime != rt {
		t.Fatalf("runtime = %+v, want %+v", transport.runtime, rt)
	}
}
