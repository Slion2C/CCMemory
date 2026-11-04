package agentstate

import (
	"strings"
	"testing"
)

func TestDeriveRecoveryRules(t *testing.T) {
	verified := Dependency{Name: "a", Status: DependencyVerified}
	partial := Dependency{Name: "b", Status: DependencyPartial, Reason: "未证明"}
	unavailable := Dependency{Name: "c", Status: DependencyUnavailable, Reason: "缺失"}
	cases := []struct {
		name        string
		ev          RecoveryEvidence
		wantReady   bool
		wantRecover string
		wantHistory string
	}{
		{
			name:        "passed resume with verified history is the only ready case",
			ev:          RecoveryEvidence{FileReadable: true, Dependencies: []Dependency{verified}, Resume: ResumePassed},
			wantReady:   true,
			wantRecover: RecoverabilityVerified,
			wantHistory: DependencyVerified,
		},
		{
			name:        "passed resume cannot override a partial dependency",
			ev:          RecoveryEvidence{FileReadable: true, Dependencies: []Dependency{verified, partial}, Resume: ResumePassed},
			wantRecover: RecoverabilityPartial,
			wantHistory: DependencyPartial,
		},
		{
			name:        "unproven resume keeps verified history at partial",
			ev:          RecoveryEvidence{FileReadable: true, Dependencies: []Dependency{verified}, Resume: ResumeUnproven},
			wantRecover: RecoverabilityPartial,
			wantHistory: DependencyVerified,
		},
		{
			name:        "empty resume value is treated as unproven",
			ev:          RecoveryEvidence{FileReadable: true, Dependencies: []Dependency{verified}},
			wantRecover: RecoverabilityPartial,
			wantHistory: DependencyVerified,
		},
		{
			name:        "unknown dependency status is never proven",
			ev:          RecoveryEvidence{FileReadable: true, Dependencies: []Dependency{{Name: "x", Status: "verified?"}}, Resume: ResumePassed},
			wantRecover: RecoverabilityPartial,
			wantHistory: DependencyPartial,
		},
		{
			name:        "unavailable dependency makes recoverability unavailable",
			ev:          RecoveryEvidence{FileReadable: true, Dependencies: []Dependency{partial, unavailable}, Resume: ResumeUnproven},
			wantRecover: RecoverabilityUnavailable,
			wantHistory: DependencyUnavailable,
		},
		{
			name:        "failed resume is unavailable even with verified history",
			ev:          RecoveryEvidence{FileReadable: true, Dependencies: []Dependency{verified}, Resume: ResumeFailed, ResumeDetail: "exit 1"},
			wantRecover: RecoverabilityUnavailable,
			wantHistory: DependencyVerified,
		},
		{
			name:        "unreadable file is unavailable regardless of other evidence",
			ev:          RecoveryEvidence{FileReadable: false, Dependencies: []Dependency{verified}, Resume: ResumePassed},
			wantRecover: RecoverabilityUnavailable,
			wantHistory: DependencyUnavailable,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DeriveRecovery(tc.ev)
			if got.Ready != tc.wantReady || got.Recoverability != tc.wantRecover || got.HistoryComplete != tc.wantHistory {
				t.Fatalf("got ready=%v recoverability=%s history=%s, want ready=%v recoverability=%s history=%s",
					got.Ready, got.Recoverability, got.HistoryComplete, tc.wantReady, tc.wantRecover, tc.wantHistory)
			}
			if got.Ready && got.Recoverability != RecoverabilityVerified {
				t.Fatal("ready report must be verified")
			}
			if !tc.wantReady && len(got.Blockers) == 0 {
				t.Fatal("a non-ready report must name its blockers")
			}
		})
	}
}

func TestDeriveRecoveryBlockerTextNamesUnprovenResume(t *testing.T) {
	deps := []Dependency{{Name: "main", Status: DependencyVerified}}
	got := DeriveRecovery(RecoveryEvidence{FileReadable: true, Dependencies: deps, Resume: ResumeUnproven})
	if len(got.Blockers) != 1 || !strings.Contains(got.Blockers[0], "未") {
		t.Fatalf("blockers = %v", got.Blockers)
	}
}

// An adapter that declares no dependencies has unknown completeness. It must
// never be treated as complete, even when resume passed.
func TestDeriveRecoveryEmptyDependenciesIsPartial(t *testing.T) {
	got := DeriveRecovery(RecoveryEvidence{FileReadable: true, Resume: ResumePassed})
	if got.Ready || got.Recoverability != RecoverabilityPartial || got.HistoryComplete != DependencyPartial {
		t.Fatalf("empty dependency list must not verify: %+v", got)
	}
}

func TestSameOrInside(t *testing.T) {
	root := t.TempDir()
	if !sameOrInside(root, root) {
		t.Fatal("same path must count as the source home")
	}
	if !sameOrInside(root+"/projects/x", root) {
		t.Fatal("a path inside the source home must count as the source home")
	}
	if sameOrInside(root+"-other", root) {
		t.Fatal("a sibling with a shared prefix must not count as inside")
	}
	if sameOrInside(t.TempDir(), root) {
		t.Fatal("an unrelated isolated directory must be allowed")
	}
}
