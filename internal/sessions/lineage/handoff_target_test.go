package lineage

import (
	"errors"
	"strings"
	"testing"
	"time"
)

const handoffSourceHash = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func handoffSourceState() State {
	return State{
		ID:      "lin-source",
		RepoKey: "git:example/repo",
		Title:   "实现交接",
		Agent:   "claude",
		HistoryHead: Head{
			Offset:  120,
			Records: 4,
			Hash:    handoffSourceHash,
		},
		Runs:        map[string]Run{"run-1": {ID: "run-1", State: "stopped"}},
		Checkpoints: map[string]Checkpoint{"cp-1": {ID: "cp-1"}},
		Open:        true,
	}
}

type testHandoffAgents struct{}

func (testHandoffAgents) Supported(agent string) bool {
	return agent == "claude" || agent == "codex"
}

func (testHandoffAgents) InferAgent(id string) string {
	if strings.Contains(id, "claude") {
		return "claude"
	}
	return "codex"
}

func (testHandoffAgents) Display(agent string) string {
	switch agent {
	case "claude":
		return "Claude"
	case "codex":
		return "Codex"
	default:
		return agent
	}
}

func TestDecideHandoffTargetCreatesEmptyChildOfSourceHead(t *testing.T) {
	source := handoffSourceState()
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)

	target, err := DecideHandoffTarget(source, "lin-target", "codex", handoffSourceHash, testHandoffAgents{}, now)
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if target.ID != "lin-target" || target.RepoKey != source.RepoKey ||
		target.Title != "实现交接（Claude → Codex）" || target.Agent != "codex" {
		t.Fatalf("target = %+v", target)
	}
	if target.Parent == nil || target.Parent.Kind != ParentKindHandoff ||
		target.Parent.LineageID != source.ID || target.Parent.CheckpointID != "" ||
		target.Parent.Head != source.HistoryHead {
		t.Fatalf("parent = %+v", target.Parent)
	}
	if len(target.Checkpoints) != 0 || len(target.Runs) != 0 {
		t.Fatalf("target carried checkpoints or runs: %+v %+v", target.Checkpoints, target.Runs)
	}
	if target.HistoryHead != EmptyHead() || target.Open {
		t.Fatalf("target should start closed with an empty head: %+v", target)
	}
	if target.UpdatedAt != now {
		t.Fatalf("updatedAt = %v", target.UpdatedAt)
	}
	// The target must never appear as a checkpoint branch of the source.
	if views := branchViews([]State{source, target}, source.ID, now); len(views) != 0 {
		t.Fatalf("handoff target appeared as branch: %+v", views)
	}
}

func TestDecideHandoffTargetUsesStoppedRunCutAfterSourceAdvanced(t *testing.T) {
	source := handoffSourceState()
	cut := source.HistoryHead
	source.HistoryHead = Head{
		Offset:  135,
		Records: 5,
		Hash:    "abcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcdefabcd",
	}
	source.Runs["run-1"] = Run{
		ID:       "run-1",
		State:    "stopped",
		Evidence: &Evidence{FinalHistory: cut},
	}
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	target, err := DecideHandoffTarget(source, "lin-target", "codex", cut.Hash, testHandoffAgents{}, now)
	if err != nil {
		t.Fatalf("decide after source advanced: %v", err)
	}
	if target.Parent == nil || target.Parent.Head != cut {
		t.Fatalf("parent head = %+v, want frozen cut %+v", target.Parent, cut)
	}
	if err := validateHandoffParent(source, target, testHandoffAgents{}); err != nil {
		t.Fatalf("advanced source rejected by parent validation: %v", err)
	}
}

func TestDecideHandoffTargetRejectsHeadThatDoesNotMatchSource(t *testing.T) {
	source := handoffSourceState()
	_, err := DecideHandoffTarget(source, "lin-target", "codex", "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210", testHandoffAgents{}, time.Now())
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
	if _, err := DecideHandoffTarget(source, "lin-source", "codex", handoffSourceHash, testHandoffAgents{}, time.Now()); !errors.Is(err, ErrConflict) {
		t.Fatalf("same id err = %v", err)
	}
}

func TestDecideHandoffTargetSupportsEitherDirectionAndRejectsSameAgent(t *testing.T) {
	source := handoffSourceState()
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)

	source.Agent = "codex"
	target, err := DecideHandoffTarget(source, "lin-target", "claude", handoffSourceHash, testHandoffAgents{}, now)
	if err != nil {
		t.Fatalf("codex to claude: %v", err)
	}
	if target.Agent != "claude" || target.Title != "实现交接（Codex → Claude）" {
		t.Fatalf("target = %+v", target)
	}
	if _, err := DecideHandoffTarget(source, "lin-target", "codex", handoffSourceHash, testHandoffAgents{}, now); !errors.Is(err, ErrConflict) {
		t.Fatalf("same agent err = %v", err)
	}
	if _, err := DecideHandoffTarget(source, "lin-target", "mystery", handoffSourceHash, testHandoffAgents{}, now); !errors.Is(err, ErrConflict) {
		t.Fatalf("unknown agent err = %v", err)
	}
}
