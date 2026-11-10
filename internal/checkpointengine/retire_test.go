package checkpointengine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestExplicitRetireRemainsProtectedAndNeverMovesWorktree(t *testing.T) {
	data, a := reclaimFixture(t)
	home := t.TempDir()
	if err := markAttemptPrepublicationFailure(a, "native-plan", "lineage", "never-started-run", home); err != nil {
		t.Fatal(err)
	}
	hash, err := attemptLedgerHash(a)
	if err != nil {
		t.Fatal(err)
	}
	result, err := retireCodeAttempt(context.Background(), data, a.dir, hash)
	if err != nil {
		t.Fatal(err)
	}
	if result.Disposition != "retired-protected" {
		t.Fatalf("false archive: %+v", result)
	}
	if _, err = os.Stat(a.wt); err != nil {
		t.Fatal("worktree moved or removed")
	}
	l, err := readAttemptLedger(a)
	if err != nil || l.State != attemptRetired || l.Retirement == nil {
		t.Fatal("retirement not durable")
	}
	if _, err = retireCodeAttempt(context.Background(), data, a.dir, hash); err != nil {
		t.Fatal(err)
	}
	called := false
	if err = applyWithAttemptIntent(a, "codex", home, "native", func() error { called = true; return nil }); err == nil || called {
		t.Fatal("retired publication allowed")
	}
}

func TestRetireInterruptedStateMirrorStaysFenced(t *testing.T) {
	data, a := reclaimFixture(t)
	home := t.TempDir()
	if err := markAttemptPrepublicationFailure(a, "native-plan", "lineage", "run", home); err != nil {
		t.Fatal(err)
	}
	hash, _ := attemptLedgerHash(a)
	if _, err := retireCodeAttempt(context.Background(), data, a.dir, hash); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.dir, "state"), []byte(attemptFailedPrepublication), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := retireCodeAttempt(context.Background(), data, a.dir, hash); err == nil {
		t.Fatal("interrupted mirror reported success")
	}
	called := false
	if err := applyWithAttemptIntent(a, "codex", home, "native", func() error { called = true; return nil }); err == nil || called {
		t.Fatal("interrupted retirement reopened")
	}
}

func TestRetireRejectsDirtyReferencesMalformedAndStaleConfirmation(t *testing.T) {
	for _, kind := range []string{"dirty", "reference", "malformed", "stale"} {
		t.Run(kind, func(t *testing.T) {
			data, a := reclaimFixture(t)
			if err := markAttemptPrepublicationFailure(a, "native-plan", "lineage", "run", t.TempDir()); err != nil {
				t.Fatal(err)
			}
			hash, _ := attemptLedgerHash(a)
			switch kind {
			case "dirty":
				if err := os.WriteFile(filepath.Join(a.wt, "untracked"), []byte("keep"), 0600); err != nil {
					t.Fatal(err)
				}
			case "reference", "malformed":
				root := filepath.Join(data, "runner", "protocol-runs")
				if err := os.MkdirAll(root, 0700); err != nil {
					t.Fatal(err)
				}
				raw := []byte(`{"run":{"id":"run"}}`)
				if kind == "malformed" {
					raw = []byte("{")
				}
				if err := os.WriteFile(filepath.Join(root, "receipt.json"), raw, 0600); err != nil {
					t.Fatal(err)
				}
			case "stale":
				hash = string(make([]byte, 64))
			}
			if _, err := retireCodeAttempt(context.Background(), data, a.dir, hash); err == nil {
				t.Fatal("protected attempt retired")
			}
		})
	}
}

func TestPublicationAndFailureStateRaceNeverDowngradesPublication(t *testing.T) {
	_, a := reclaimFixture(t)
	home := t.TempDir()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = markAttemptPrepublicationFailure(a, "native-plan", "lineage", "run", home)
	}()
	go func() {
		defer wg.Done()
		_ = applyWithAttemptIntent(a, "codex", home, "native", func() error { return errors.New("crash-after-intent") })
	}()
	wg.Wait()
	l, err := readAttemptLedger(a)
	if err != nil {
		t.Fatal(err)
	}
	if l.Publication != nil && l.State == attemptFailedPrepublication {
		t.Fatal("publication downgraded")
	}
}

func TestFailedPrepublicationStateIsDurableAndCannotPublish(t *testing.T) {
	_, a := reclaimFixture(t)
	home := t.TempDir()
	if err := markAttemptPrepublicationFailure(a, "native-plan", "lineage", "run", home); err != nil {
		t.Fatal(err)
	}
	l, err := readAttemptLedger(a)
	if err != nil || l.Version != 2 || !l.CodeVerified || l.State != attemptFailedPrepublication || l.Publication != nil {
		t.Fatalf("failure ledger: %+v %v", l, err)
	}
	called := false
	if err = applyWithAttemptIntent(a, "codex", home, "native", func() error { called = true; return nil }); err == nil || called {
		t.Fatal("failed attempt republished")
	}
	if err = writeAttemptState(a, attemptCodeOK); err == nil {
		t.Fatal("failed state reopened")
	}
}

func TestPrepublicationFailureDoesNotDowngradePublicationOrExistingNative(t *testing.T) {
	for _, kind := range []string{"published", "existing-native", "legacy"} {
		t.Run(kind, func(t *testing.T) {
			_, a := reclaimFixture(t)
			home := t.TempDir()
			switch kind {
			case "published":
				_ = applyWithAttemptIntent(a, "codex", home, "native", func() error { return errors.New("partial apply") })
			case "existing-native":
				if err := os.Mkdir(filepath.Join(home, "sessions"), 0700); err != nil {
					t.Fatal(err)
				}
			case "legacy":
				l, _ := readAttemptLedger(a)
				l.Version = 1
				l.AttemptID = ""
				if err := saveAttemptLedger(a, l); err != nil {
					t.Fatal(err)
				}
			}
			if err := markAttemptPrepublicationFailure(a, "native-plan", "lineage", "run", home); err == nil {
				t.Fatal("ambiguous attempt downgraded")
			}
		})
	}
}
