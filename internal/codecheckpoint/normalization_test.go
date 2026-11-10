package codecheckpoint

import (
	"context"
	"path/filepath"
	"testing"

	"agentrepo/internal/storage/gitcheckpoint"
)

func TestCaptureUsesSameGitTreeAsWorkspaceCheckpoint(t *testing.T) {
	for _, rule := range []string{"autocrlf", "attributes", "binary", "raw"} {
		t.Run(rule, func(t *testing.T) {
			repo := newRepo(t)
			testGit(t, repo, "config", "core.autocrlf", "false")
			content := "one\r\ntwo\r\n"
			switch rule {
			case "autocrlf":
				testGit(t, repo, "config", "core.autocrlf", "true")
			case "attributes":
				writeFile(t, repo, ".gitattributes", "*.txt text eol=lf\n")
			case "binary":
				testGit(t, repo, "config", "core.autocrlf", "true")
				content = "one\x00\r\ntwo\r\n"
			}
			writeFile(t, repo, "file.txt", content)
			crlf := "false"
			if rule == "autocrlf" || rule == "binary" {
				crlf = "true"
			}
			testGit(t, repo, "-c", "core.autocrlf="+crlf, "add", "-A")
			testGit(t, repo, "commit", "-qm", "base")
			want := testGit(t, repo, "rev-parse", "HEAD^{tree}")
			before := readString(t, filepath.Join(repo, "file.txt"))
			var snapshot string
			for i, id := range []string{"first", "second"} {
				pkg, err := Capture(context.Background(), captureReq(repo, tmpDir(t), id))
				if err != nil {
					t.Fatal(err)
				}
				if pkg.Manifest.TreeSHA != want {
					t.Fatalf("capture %d changed clean tree: got %s want %s", i, pkg.Manifest.TreeSHA, want)
				}
				if snapshot != "" && snapshot != pkg.Manifest.SnapshotSHA {
					t.Fatal("unchanged content produced a different snapshot commit")
				}
				snapshot = pkg.Manifest.SnapshotSHA
				ws, err := gitcheckpoint.Capture(context.Background(), repo)
				if err != nil {
					t.Fatal(err)
				}
				if ws.Tree != pkg.Manifest.TreeSHA {
					t.Fatal("workspace and bundle disagree")
				}
				if ws.Commit != testGit(t, repo, "rev-parse", "HEAD") {
					t.Fatal("clean workspace capture created an empty commit")
				}
				wt := restoreFresh(t, pkg)
				again, err := Capture(context.Background(), captureReq(wt, tmpDir(t), "restored"))
				if err != nil {
					t.Fatal(err)
				}
				if again.Manifest.TreeSHA != want || again.Manifest.SnapshotSHA != snapshot {
					t.Fatal("restore and recapture changed code snapshot")
				}
				restoredWorkspace, err := gitcheckpoint.Capture(context.Background(), wt)
				if err != nil {
					t.Fatal(err)
				}
				if restoredWorkspace.Commit != snapshot {
					t.Fatal("workspace capture did not reuse restored bundle snapshot")
				}
			}
			if got := readString(t, filepath.Join(repo, "file.txt")); got != before {
				t.Fatal("capture changed source bytes")
			}
		})
	}
}

func TestCaptureNormalizesRealEditsWithoutChangingSourceIndex(t *testing.T) {
	repo := newRepo(t)
	testGit(t, repo, "config", "core.autocrlf", "true")
	testGit(t, repo, "config", "core.splitIndex", "true")
	writeFile(t, repo, "file.txt", "base\r\n")
	testGit(t, repo, "-c", "core.autocrlf=true", "add", "-A")
	testGit(t, repo, "commit", "-qm", "base")
	writeFile(t, repo, "file.txt", "staged\r\n")
	testGit(t, repo, "-c", "core.autocrlf=true", "add", "-A")
	writeFile(t, repo, "file.txt", "unstaged\r\n")
	writeFile(t, repo, "new.txt", "new\r\n")
	before := stateOf(t, repo)
	pkg, err := Capture(context.Background(), captureReq(repo, tmpDir(t), "dirty"))
	if err != nil {
		t.Fatal(err)
	}
	assertSameState(t, "capture", before, stateOf(t, repo))
	ws, err := gitcheckpoint.Capture(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if pkg.Manifest.TreeSHA != ws.Tree {
		t.Fatal("real edits differ between capture paths")
	}
	if pkg.Manifest.TreeSHA == testGit(t, repo, "rev-parse", "HEAD^{tree}") {
		t.Fatal("real edits were discarded")
	}
	wt := restoreFresh(t, pkg)
	if got := readString(t, filepath.Join(wt, "file.txt")); got != "unstaged\n" {
		t.Fatalf("lost unstaged content: %q", got)
	}
	if got := readString(t, filepath.Join(wt, "new.txt")); got != "new\n" {
		t.Fatalf("lost untracked content: %q", got)
	}
}
