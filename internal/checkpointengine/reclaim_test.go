package checkpointengine

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/codecheckpoint"
)

func reclaimFixture(t *testing.T) (string, Attempt) {
	t.Helper()
	user := makeGitRepo(t)
	pkg, err := codecheckpoint.Capture(context.Background(), codecheckpoint.CaptureRequest{SourceRoot: user, OutputDir: t.TempDir(), CheckpointID: "ckpt-preview"})
	if err != nil {
		t.Fatal(err)
	}
	data := t.TempDir()
	a, err := restoreCodeFiles(context.Background(), data, "ckpt-preview", pkg.ManifestPath, pkg.BundlePath)
	if err != nil {
		t.Fatal(err)
	}
	return data, a
}

func hasReclaimReason(p ReclaimPreview, want string) bool {
	for _, r := range p.Reasons {
		if strings.Contains(r, want) {
			return true
		}
	}
	return false
}

func TestReclaimPreviewActualGitDirtyUntrackedIgnoredAndExtra(t *testing.T) {
	for _, kind := range []string{"clean", "dirty", "untracked", "ignored", "extra"} {
		t.Run(kind, func(t *testing.T) {
			data, a := reclaimFixture(t)
			switch kind {
			case "dirty":
				os.WriteFile(filepath.Join(a.wt, "a.txt"), []byte("changed"), 0600)
			case "untracked":
				os.WriteFile(filepath.Join(a.wt, "new.txt"), []byte("new"), 0600)
			case "ignored":
				os.WriteFile(filepath.Join(a.wt, ".gitignore"), []byte("ignored.txt\n"), 0600)
				os.WriteFile(filepath.Join(a.wt, "ignored.txt"), []byte("new"), 0600)
			case "extra":
				os.WriteFile(filepath.Join(a.dir, "user-file"), []byte("keep"), 0600)
			}
			p := previewCodeAttempt(context.Background(), data, a.dir)
			if p.Disposition != "protected" || !hasReclaimReason(p, "state-protected: code-ok") || !hasReclaimReason(p, "reference-scan-incomplete") {
				t.Fatalf("preview = %+v", p)
			}
			if kind == "dirty" || kind == "untracked" || kind == "ignored" {
				if !hasReclaimReason(p, "git-dirty") {
					t.Fatalf("dirty not diagnosed: %+v", p)
				}
			}
			if kind == "extra" && !hasReclaimReason(p, "extra-attempt-entry") {
				t.Fatalf("extra not diagnosed: %+v", p)
			}
			if _, err := os.Stat(filepath.Join(a.wt, "a.txt")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestReclaimPublicationIntentDurableBeforeApplyAndCrash(t *testing.T) {
	data, a := reclaimFixture(t)
	home := t.TempDir()
	crash := errors.New("simulated crash after native write")
	err := applyWithAttemptIntent(a, "codex", home, preflightSessionID, func() error {
		l, err := readAttemptLedger(a)
		if err != nil || l.State != "publication-intent" || l.Publication == nil || l.Publication.CWD != a.wt || l.Publication.Home != home {
			t.Fatalf("intent not durable before apply: %+v %v", l, err)
		}
		return crash
	})
	if !errors.Is(err, crash) {
		t.Fatal(err)
	}
	p := previewCodeAttempt(context.Background(), data, a.dir)
	if p.Disposition != "protected" || !hasReclaimReason(p, "native-publication-intent") {
		t.Fatalf("crash window unprotected: %+v", p)
	}
}

func TestReclaimUnknownHistoricalEscapeAndRestoreLockProtected(t *testing.T) {
	data, a := reclaimFixture(t)
	unlock, err := lockCodeAttempt(a)
	if err != nil {
		t.Fatal(err)
	}
	p := previewCodeAttempt(context.Background(), data, a.dir)
	unlock()
	if !hasReclaimReason(p, "restore-lock-held-or-unknown") {
		t.Fatalf("active restore = %+v", p)
	}
	l, err := readAttemptLedger(a)
	if err != nil {
		t.Fatal(err)
	}
	l.State = "unknown-future-state"
	if err = saveAttemptLedger(a, l); err != nil {
		t.Fatal(err)
	}
	p = previewCodeAttempt(context.Background(), data, a.dir)
	if !hasReclaimReason(p, "state-protected: unknown") {
		t.Fatalf("unknown state = %+v", p)
	}
	if err = os.Remove(ledgerPath(a)); err != nil {
		t.Fatal(err)
	}
	p = previewCodeAttempt(context.Background(), data, a.dir)
	if !hasReclaimReason(p, "ownership-ledger-missing-or-unknown") {
		t.Fatalf("legacy = %+v", p)
	}
	p = previewCodeAttempt(context.Background(), data, t.TempDir())
	if !hasReclaimReason(p, "path-outside") {
		t.Fatalf("escape = %+v", p)
	}
}

func TestReclaimLedgerFailurePreventsNativeApply(t *testing.T) {
	_, a := reclaimFixture(t)
	if err := os.Remove(ledgerPath(a)); err != nil {
		t.Fatal(err)
	}
	called := false
	err := applyWithAttemptIntent(a, "codex", t.TempDir(), preflightSessionID, func() error { called = true; return nil })
	if err == nil || called {
		t.Fatalf("missing ledger: called=%v err=%v", called, err)
	}
}

func TestReclaimPreviewRepeatedCLIHasNoArchiveDelete(t *testing.T) {
	data, a := reclaimFixture(t)
	var first, second bytes.Buffer
	opts := ReclaimOptions{DataDir: data, Attempt: a.dir, Output: &first}
	if err := Reclaim(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	opts.Output = &second
	if err := Reclaim(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	if first.String() != second.String() || !strings.Contains(first.String(), `"disposition":"protected"`) {
		t.Fatalf("repeat preview differs: %s / %s", &first, &second)
	}
	if _, err := os.Stat(a.wt); err != nil {
		t.Fatal(err)
	}
}

func TestReclaimSymlinkProtected(t *testing.T) {
	data, a := reclaimFixture(t)
	link := filepath.Join(filepath.Dir(a.dir), "attempt-link")
	if err := os.Symlink(a.dir, link); err != nil {
		t.Skipf("host symlink privilege unavailable: %v", err)
	}
	p := previewCodeAttempt(context.Background(), data, link)
	if !hasReclaimReason(p, "attempt-path") {
		t.Fatalf("symlink = %+v", p)
	}
}
