package gitcheckpoint_test

import (
	"agentrepo/internal/storage/gitcheckpoint"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIntegrateConflictCanRunAndRetryDoesNotMergeAgain(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-b", "main")
	git(t, dir, "config", "user.name", "test")
	git(t, dir, "config", "user.email", "test@example.invalid")
	write := func(value string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "file"), []byte(value+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("base")
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-m", "base")
	base := git(t, dir, "rev-parse", "HEAD")
	write("from B")
	git(t, dir, "commit", "-am", "B")
	incoming := git(t, dir, "rev-parse", "HEAD")
	git(t, dir, "checkout", "--detach", base)
	write("from A")
	git(t, dir, "commit", "-am", "A")
	receipt := filepath.Join(t.TempDir(), "merge.json")
	r, err := gitcheckpoint.Integrate(context.Background(), dir, receipt, incoming)
	if err != nil || r.Status != "conflict" || len(r.Conflicts) != 1 {
		t.Fatalf("result=%+v err=%v", r, err)
	}
	stages := git(t, dir, "ls-files", "--stage")
	merge := git(t, dir, "rev-parse", "MERGE_HEAD")
	snapshot, err := gitcheckpoint.Capture(context.Background(), dir)
	if err != nil {
		t.Fatal("conflict must remain capturable", err)
	}
	if stages != git(t, dir, "ls-files", "--stage") || merge != git(t, dir, "rev-parse", "MERGE_HEAD") {
		t.Fatal("capture changed actual conflict state")
	}
	actual, err := os.ReadFile(filepath.Join(dir, "file"))
	if err != nil {
		t.Fatal(err)
	}
	if got := git(t, dir, "show", snapshot.Commit+":file"); strings.ReplaceAll(strings.TrimSpace(string(actual)), "\r\n", "\n") != got {
		t.Fatal("snapshot lost current conflict contents")
	}
	write("resolved by agent")
	again, err := gitcheckpoint.Integrate(context.Background(), dir, receipt, incoming)
	if err != nil || again.Status != "conflict" {
		t.Fatalf("retry=%+v %v", again, err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "file"))
	if string(data) != "resolved by agent\n" {
		t.Fatal("retry overwrote agent edits")
	}
	if err = gitcheckpoint.AbortIntegration(context.Background(), dir, receipt); err == nil {
		t.Fatal("abort overwrote subsequent edits")
	}
	if got := git(t, dir, "rev-parse", "--abbrev-ref", "HEAD"); got != "HEAD" {
		t.Fatal(got)
	}
	// Simulate a crash after Git created the conflict but before the outcome
	// journal was durable: the intent alone must never authorize rollback.
	r.Status = "applying"
	r.OwnMerge = false
	data, err = json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(receipt, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err = gitcheckpoint.AbortIntegration(context.Background(), dir, receipt); err == nil {
		t.Fatal("uncertain attempt falsely acknowledged abort")
	}
}

func TestIntegrateGitPoliciesAndSafeWorktree(t *testing.T) {
	for _, mode := range []string{"fast-forward", "merge", "dirty-unrelated", "dirty-overlap", "unrelated-history", "abort-worktree", "unborn"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			git(t, dir, "init", "-b", "main")
			git(t, dir, "config", "user.name", "test")
			git(t, dir, "config", "user.email", "test@example.invalid")
			write := func(name, value string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
					t.Fatal(err)
				}
			}
			write("file", "base\n")
			write("local", "local\n")
			git(t, dir, "add", ".")
			git(t, dir, "commit", "-m", "base")
			base := git(t, dir, "rev-parse", "HEAD")
			write("file", "B\n")
			git(t, dir, "commit", "-am", "B")
			incoming := git(t, dir, "rev-parse", "HEAD")
			git(t, dir, "reset", "--hard", base)
			switch mode {
			case "merge":
				write("other", "A\n")
				git(t, dir, "add", ".")
				git(t, dir, "commit", "-m", "A")
			case "dirty-unrelated":
				write("local", "uncommitted\n")
			case "dirty-overlap":
				write("file", "uncommitted\n")
			case "unrelated-history":
				git(t, dir, "checkout", "--orphan", "unrelated")
				git(t, dir, "commit", "-am", "other root")
			case "abort-worktree":
				write("file", "A\n")
				git(t, dir, "commit", "-am", "A")
			case "unborn":
				git(t, dir, "symbolic-ref", "HEAD", "refs/heads/unborn")
				git(t, dir, "rm", "-rf", ".")
			}
			receipt := filepath.Join(t.TempDir(), "receipt.json")
			r, err := gitcheckpoint.Integrate(ctx, dir, receipt, incoming)
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "dirty-overlap", "unrelated-history":
				if r.Status != "refused" || r.Result != "" {
					t.Fatalf("%+v", r)
				}
			case "abort-worktree":
				if r.Status != "conflict" {
					t.Fatalf("%+v", r)
				}
				if err := gitcheckpoint.AbortIntegration(ctx, dir, receipt); err != nil {
					t.Fatal(err)
				}
				if got, _ := os.ReadFile(filepath.Join(dir, "file")); strings.TrimSpace(string(got)) != "A" {
					t.Fatalf("lost original: %s", got)
				}
				dest := filepath.Join(t.TempDir(), "tree")
				if err := gitcheckpoint.EnsureWorktree(ctx, dir, dest, incoming); err != nil {
					t.Fatal(err)
				}
				if err := gitcheckpoint.EnsureWorktree(ctx, dir, dest, incoming); err != nil {
					t.Fatal(err)
				}
				if got := git(t, dest, "rev-parse", "HEAD"); got != incoming {
					t.Fatal(got)
				}
			default:
				if r.Status != "merged" || r.Result == "" {
					t.Fatalf("%+v", r)
				}
				if got := git(t, dir, "rev-parse", "--abbrev-ref", "HEAD"); mode != "unborn" && got != "main" {
					t.Fatal(got)
				}
				if mode == "dirty-unrelated" {
					got, _ := os.ReadFile(filepath.Join(dir, "local"))
					if string(got) != "uncommitted\n" {
						t.Fatal("lost edits")
					}
				}
				again, err := gitcheckpoint.Integrate(ctx, dir, receipt+"2", incoming)
				if err != nil || again.Status != "unchanged" {
					t.Fatalf("%+v %v", again, err)
				}
			}
		})
	}
}

func TestIntegratePreservesIgnoredCollision(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-b", "main")
	git(t, dir, "config", "user.name", "test")
	git(t, dir, "config", "user.email", "test@example.invalid")
	git(t, dir, "config", "core.autocrlf", "false")
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("local.env\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", ".")
	git(t, dir, "commit", "-m", "base")
	base := git(t, dir, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(dir, "local.env"), []byte("incoming"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", "-f", "local.env")
	git(t, dir, "commit", "-m", "incoming")
	incoming := git(t, dir, "rev-parse", "HEAD")
	git(t, dir, "reset", "--hard", base)
	if err := os.WriteFile(filepath.Join(dir, "local.env"), []byte("local credentials"), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := gitcheckpoint.Integrate(context.Background(), dir, filepath.Join(t.TempDir(), "attempt.json"), incoming)
	if err != nil || r.Status != "refused" {
		t.Fatalf("%+v %v", r, err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "local.env"))
	if err != nil || string(got) != "local credentials" {
		t.Fatalf("local ignored content lost: %q %v", got, err)
	}
}

func TestEnsureWorktreeRejectsOrdinarySubdirectory(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init", "-b", "main")
	git(t, dir, "config", "user.name", "test")
	git(t, dir, "config", "user.email", "test@example.invalid")
	git(t, dir, "commit", "--allow-empty", "-m", "base")
	target := filepath.Join(dir, "data", "worktree")
	if err := os.MkdirAll(target, 0700); err != nil {
		t.Fatal(err)
	}
	if err := gitcheckpoint.EnsureWorktree(context.Background(), dir, target, git(t, dir, "rev-parse", "HEAD")); err == nil {
		t.Fatal("ordinary directory mistaken for worktree")
	}
}
