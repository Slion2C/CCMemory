package sqlite

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"agentrepo/internal/handoff"
)

func TestHandoffTreeMigrationPreservesLegacyCommit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hub.db")
	old := openSchemaAt(t, path, 27)
	insertLineageRow(t, old, "lin-legacy")
	_, err := old.write.ExecContext(context.Background(), `INSERT INTO handoffs
		(id,status,source_lineage_id,source_agent,target_agent,source_commit,created_at,updated_at)
		VALUES ('ho-legacy','failed','lin-legacy','claude','codex','old-commit',
		'2026-11-09T00:00:00Z','2026-11-09T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	upgraded, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer upgraded.Close()
	record, err := upgraded.Handoff(context.Background(), "ho-legacy")
	if err != nil {
		t.Fatal(err)
	}
	if record.SourceCommit != "old-commit" || record.SourceTreeSHA != "" {
		t.Fatalf("migration invented or discarded source evidence: %+v", record)
	}
}

func insertLineageRow(t *testing.T, s *Store, id string) {
	t.Helper()
	if _, err := s.write.ExecContext(context.Background(),
		`INSERT INTO protocol_lineages(lineage_id, state_json) VALUES(?, '{}')`, id); err != nil {
		t.Fatalf("insert lineage %s: %v", id, err)
	}
}

func handoffRecord(source string) handoff.Record {
	return handoff.Record{
		ID:              "ho-" + source,
		Status:          handoff.StatusRequested,
		SourceLineageID: source,
		SourceAgent:     "claude",
		SourceDeviceID:  "dev-source",
		TargetAgent:     "codex",
		TargetDeviceID:  "dev-target",
		TargetCwd:       "/work/repo",
		CreatedAt:       time.Date(2026, 11, 8, 9, 0, 0, 0, time.UTC),
		UpdatedAt:       time.Date(2026, 11, 8, 9, 0, 0, 0, time.UTC),
	}
}

func TestHandoffRoundTrip(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	insertLineageRow(t, s, "lin-source")
	insertLineageRow(t, s, "lin-target")

	want := handoffRecord("lin-source")
	want.SourceCWD = "/work/source"
	want.SourceRepoKey = "git:repo"
	want.SourceCommit = "abc123"
	want.SourceTreeSHA = "tree123"
	want.SourcePreflight = handoff.PreflightPassed
	want.SourcePreflightMessage = "源工作区干净"
	want.TargetPreflight = handoff.PreflightPassed
	want.TargetPreflightMessage = "目标 Agent 可用"
	want.SourceCopyID = "copy-1"
	want.CutID = "cut-1"
	want.SourceHead = "head-1"
	want.SourceAdapterVersion = "claude-v1"
	want.TargetLineageID = "lin-target"
	want.TargetCreateProof = handoff.TargetCreateProofNotStarted
	want.Attempt = 2
	want.Status = handoff.StatusSummaryReady
	want.SummarySHA256 = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	want.SummaryBytes = 4096
	want.SummaryTokensEstimated = 1024
	want.SkillVersion = "skill-hash"
	want.RedactionRuleVersion = "redact-v3"
	want.RedactionCount = 7
	want.TargetTurnStatus = "timeout"
	want.TargetRecovered = true
	want.HubRedactionRuleVersion = "redact-v3"
	want.HubRedactionCount = 3
	want.UpdatedAt = want.CreatedAt.Add(time.Minute)

	if err := s.CreateHandoff(ctx, want); err != nil {
		t.Fatalf("create: %v", err)
	}
	got, err := s.Handoff(ctx, want.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip mismatch:\ngot  %+v\nwant %+v", got, want)
	}

	active, ok, err := s.ActiveHandoff(ctx, "lin-source")
	if err != nil {
		t.Fatalf("active: %v", err)
	}
	if !ok || active.ID != want.ID {
		t.Fatalf("active = %+v, %v", active, ok)
	}

	want.Status = handoff.StatusReady
	want.ReadyAt = want.UpdatedAt.Add(time.Minute)
	want.UpdatedAt = want.ReadyAt
	if err := s.UpdateHandoff(ctx, want); err != nil {
		t.Fatalf("update: %v", err)
	}
	got, err = s.Handoff(ctx, want.ID)
	if err != nil {
		t.Fatalf("get updated: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("updated mismatch:\ngot  %+v\nwant %+v", got, want)
	}
	if _, ok, err := s.ActiveHandoff(ctx, "lin-source"); err != nil || ok {
		t.Fatalf("active after ready = %v, %v", ok, err)
	}

	all, err := s.HandoffsBySource(ctx, "lin-source")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(all) != 1 || all[0].ID != want.ID {
		t.Fatalf("list = %+v", all)
	}
	if _, err := s.Handoff(ctx, "missing"); !errors.Is(err, handoff.ErrNotFound) {
		t.Fatalf("missing err = %v", err)
	}
	missing := handoffRecord("lin-source")
	missing.ID = "missing"
	if err := s.UpdateHandoff(ctx, missing); !errors.Is(err, handoff.ErrNotFound) {
		t.Fatalf("update missing err = %v", err)
	}
}

func TestHandoffActiveSourceIsUnique(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	insertLineageRow(t, s, "lin-a")
	insertLineageRow(t, s, "lin-b")

	first := handoffRecord("lin-a")
	if err := s.CreateHandoff(ctx, first); err != nil {
		t.Fatalf("create first: %v", err)
	}

	second := handoffRecord("lin-a")
	second.ID = "ho-second"
	if err := s.CreateHandoff(ctx, second); !errors.Is(err, handoff.ErrActiveConflict) {
		t.Fatalf("second active err = %v", err)
	}

	other := handoffRecord("lin-b")
	if err := s.CreateHandoff(ctx, other); err != nil {
		t.Fatalf("other source: %v", err)
	}

	first.Status = handoff.StatusCancelled
	if err := s.UpdateHandoff(ctx, first); err != nil {
		t.Fatalf("cancel first: %v", err)
	}
	if err := s.CreateHandoff(ctx, second); err != nil {
		t.Fatalf("create after cancel: %v", err)
	}

	// A failed record is not active: a new handoff may start, but retrying the
	// failed record into an active state must still lose to the active one.
	failed := handoffRecord("lin-b")
	failed.ID = "ho-failed"
	failed.Status = handoff.StatusFailed
	failed.FailureCode = handoff.FailurePreflightFailed
	failed.FailureMessage = "离线"
	if err := s.CreateHandoff(ctx, failed); err != nil {
		t.Fatalf("create failed: %v", err)
	}
	retry := failed
	retry.Status = handoff.StatusPreflighting
	retry.FailureCode = ""
	retry.FailureMessage = ""
	if err := s.UpdateHandoff(ctx, retry); !errors.Is(err, handoff.ErrActiveConflict) {
		t.Fatalf("retry to active err = %v", err)
	}
}

func TestHandoffCascadesWithLineageDelete(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	insertLineageRow(t, s, "lin-source")
	insertLineageRow(t, s, "lin-target")

	record := handoffRecord("lin-source")
	record.TargetLineageID = "lin-target"
	if err := s.CreateHandoff(ctx, record); err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := s.write.ExecContext(ctx, `DELETE FROM protocol_lineages WHERE lineage_id=?`, "lin-target"); err != nil {
		t.Fatalf("delete target: %v", err)
	}
	if _, err := s.Handoff(ctx, record.ID); !errors.Is(err, handoff.ErrNotFound) {
		t.Fatalf("after target delete err = %v", err)
	}

	insertLineageRow(t, s, "lin-target")
	if err := s.CreateHandoff(ctx, record); err != nil {
		t.Fatalf("recreate: %v", err)
	}
	if _, err := s.write.ExecContext(ctx, `DELETE FROM protocol_lineages WHERE lineage_id=?`, "lin-source"); err != nil {
		t.Fatalf("delete source: %v", err)
	}
	if _, err := s.Handoff(ctx, record.ID); !errors.Is(err, handoff.ErrNotFound) {
		t.Fatalf("after source delete err = %v", err)
	}
}

func TestCreateHandoffValidatesRecord(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	insertLineageRow(t, s, "lin-source")

	bad := handoffRecord("lin-source")
	bad.TargetCwd = ""
	if err := s.CreateHandoff(ctx, bad); err == nil {
		t.Fatal("invalid record accepted")
	}
	bad = handoffRecord("lin-source")
	bad.Status = handoff.StatusFailed
	if err := s.CreateHandoff(ctx, bad); err == nil {
		t.Fatal("failed record without failure code accepted")
	}
}
