package lineage

import (
	"testing"
	"time"
)

func TestBranchViewsIncludeOnlyForkParents(t *testing.T) {
	now := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	branch := &CheckpointBranch{Status: "pending", DeviceID: "a", CreatedAt: now}
	cases := []struct {
		name  string
		kind  string
		want  int
		label string
	}{
		{name: "fork", kind: ParentKindFork, want: 1, label: "fork"},
		{name: "handoff", kind: ParentKindHandoff, want: 0, label: "handoff"},
		{name: "legacy without kind", kind: "", want: 1, label: "legacy"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			states := []State{
				{ID: "parent"},
				{ID: "child", Branch: branch, Parent: &Parent{Kind: tc.kind, LineageID: "parent"}},
			}
			views := branchViews(states, "parent", now)
			if len(views) != tc.want {
				t.Fatalf("%s parent produced %d branch views, want %d", tc.label, len(views), tc.want)
			}
		})
	}
}

func TestWorkspaceTraversalReachesHandoffSource(t *testing.T) {
	rows := []Listening{
		{LineageID: "source", DeviceID: "a", CWD: "/repo", RepoKey: "local:a:repo"},
	}
	target := State{ID: "target", Parent: &Parent{Kind: ParentKindHandoff, LineageID: "source"}}
	if got := workspaceFor(target, rows); got == nil || got.CWD != "/repo" {
		t.Fatalf("handoff target did not reach source workspace: %+v", got)
	}
}
