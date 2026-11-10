package handoffengine_test

import (
	"testing"

	"agentrepo/internal/handoffengine"
)

func TestUnconfirmedInputReason(t *testing.T) {
	tests := []struct {
		name  string
		input []handoffengine.ExecutionInput
		want  string
	}{
		{name: "no execution row", want: ""},
		{
			name:  "delivered input",
			input: []handoffengine.ExecutionInput{{Key: "lin-source", InputStates: []string{"delivered"}}},
			want:  "",
		},
		{
			name:  "queued input",
			input: []handoffengine.ExecutionInput{{Key: "lin-source", InputStates: []string{"queued"}}},
			want:  "源会话仍有未确认的输入",
		},
		{
			name:  "input lock held",
			input: []handoffengine.ExecutionInput{{Key: "lin-source", InputHolder: "device:dev-source"}},
			want:  "源会话仍有等待确认的输入",
		},
		{
			name:  "other lineage",
			input: []handoffengine.ExecutionInput{{Key: "lin-other", InputHolder: "device:dev-source"}},
			want:  "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := handoffengine.UnconfirmedInputReason(tt.input, "lin-source"); got != tt.want {
				t.Fatalf("reason = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestCheckTargetWorkspaceMatchesSource(t *testing.T) {
	valid := handoffengine.Workspace{IsGit: true, StatusKnown: true, Clean: true, HeadSHA: "abc", RepoKey: "git:repo"}
	if outcome, ok := handoffengine.CheckTargetWorkspace(valid, "git:repo", "abc", ""); !ok {
		t.Fatalf("matching target rejected: %+v", outcome)
	}
	if outcome, ok := handoffengine.CheckTargetWorkspace(valid, "git:other", "abc", ""); ok || outcome.Message == "" {
		t.Fatalf("different repository accepted: %+v", outcome)
	}
	if outcome, ok := handoffengine.CheckTargetWorkspace(valid, "git:repo", "other", ""); ok || outcome.Message == "" {
		t.Fatalf("different commit accepted: %+v", outcome)
	}
	if _, ok := handoffengine.CheckTargetWorkspace(valid, "", "", ""); !ok {
		t.Fatal("missing source evidence should skip comparison")
	}
}

func TestCheckTargetWorkspaceComparesContentAcrossSnapshotCommits(t *testing.T) {
	target := handoffengine.Workspace{IsGit: true, StatusKnown: true, Clean: true, HeadSHA: "target-snapshot", TreeSHA: "same-tree", RepoKey: "git:repo"}
	if _, ok := handoffengine.CheckTargetWorkspace(target, "git:repo", "source-commit", "same-tree"); !ok {
		t.Fatal("identical code rejected because snapshot commit differs")
	}
	for _, tree := range []string{"different-tree", ""} {
		target.TreeSHA = tree
		if _, ok := handoffengine.CheckTargetWorkspace(target, "git:repo", "source-commit", "same-tree"); ok {
			t.Fatal("unverified or different code accepted")
		}
	}
}

func TestCheckWorkspace(t *testing.T) {
	valid := handoffengine.Workspace{IsGit: true, StatusKnown: true, Clean: true, HeadSHA: "abc", RepoKey: "git:repo"}
	if outcome, ok := handoffengine.CheckWorkspace(valid); !ok {
		t.Fatalf("valid workspace rejected: %+v", outcome)
	}
	cases := map[string]handoffengine.Workspace{
		"not git":        {StatusKnown: true, Clean: true, HeadSHA: "abc", RepoKey: "git:repo"},
		"unknown status": {IsGit: true, Clean: true, HeadSHA: "abc", RepoKey: "git:repo"},
		"dirty":          {IsGit: true, StatusKnown: true, HeadSHA: "abc", RepoKey: "git:repo"},
		"no head":        {IsGit: true, StatusKnown: true, Clean: true, RepoKey: "git:repo"},
		"no repo key":    {IsGit: true, StatusKnown: true, Clean: true, HeadSHA: "abc"},
	}
	for name, workspace := range cases {
		t.Run(name, func(t *testing.T) {
			outcome, ok := handoffengine.CheckWorkspace(workspace)
			if ok || outcome.Passed || outcome.Message == "" {
				t.Fatalf("invalid workspace accepted: %+v", outcome)
			}
		})
	}
}
