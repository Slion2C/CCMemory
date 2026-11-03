package lineage

import (
	"testing"
)

func TestWorkspaceUsesDiscoveryRowAndParentFallback(t *testing.T) {
	rows := []Listening{
		{LineageID: "parent", DeviceID: "a", CWD: `C:\work`, RepoKey: "git:host/org/repo"},
		{LineageID: "other", DeviceID: "b", CWD: `D:\other`, RepoKey: "local:b"},
	}
	direct := workspaceFor(State{ID: "parent"}, rows)
	if direct == nil || direct.DeviceID != "a" || direct.CWD != `C:\work` || direct.RepoKey != "git:host/org/repo" || !direct.IsGit {
		t.Fatalf("direct workspace = %+v", direct)
	}
	forked := workspaceFor(State{ID: "child", Parent: &Parent{LineageID: "parent"}}, rows)
	if forked == nil || forked.CWD != direct.CWD {
		t.Fatalf("fork did not inherit its parent's workspace: %+v", forked)
	}
	if workspaceFor(State{ID: "missing"}, rows) != nil {
		t.Fatal("invented a workspace without a discovery row")
	}
}

func TestRecordChainUsesEveryByteAndCompleteRecords(t *testing.T) {
	base := EmptyHead()
	first, err := Advance(base, []string{"{\"text\":\"hello\"}\n"})
	if err != nil {
		t.Fatal(err)
	}
	second, _ := Advance(base, []string{"{\"text\":\"world\"}\n"})
	if first == second || first.Records != 1 {
		t.Fatal("record content not chained")
	}
	for _, line := range []string{"{}", "{}\n{}\n", "\xff\n", "not-json\n", "\n"} {
		if _, err := Advance(base, []string{line}); err == nil {
			t.Errorf("accepted incomplete/invalid record %q", line)
		}
	}
	all, _ := Advance(base, []string{"{}\n", "[]\n"})
	one, _ := Advance(base, []string{"{}\n"})
	split, _ := Advance(one, []string{"[]\n"})
	if all != split {
		t.Fatal("batch boundaries changed the chain")
	}
}
