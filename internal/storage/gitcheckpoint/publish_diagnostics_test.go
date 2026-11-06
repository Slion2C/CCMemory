package gitcheckpoint

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"
)

func pushGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s %v", args, out, err)
	}
	return strings.TrimSpace(string(out))
}

func commitFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	pushGit(t, dir, "add", name)
	pushGit(t, dir, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", "commit", "-m", name)
	return pushGit(t, dir, "rev-parse", "HEAD")
}

// publishFixture returns a work repo with two commits and an "origin" pointing at a
// local bare repo. The bare repo lives in a short directory so ref lock paths stay
// below the Windows 260-character limit.
func publishFixture(t *testing.T) (dir, a, b string) {
	t.Helper()
	base, err := os.MkdirTemp("", "gc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	remote := filepath.Join(base, "r.git")
	pushGit(t, base, "init", "--bare", remote)
	dir = filepath.Join(base, "w")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	pushGit(t, dir, "init")
	a = commitFile(t, dir, "a.txt", "one\n")
	b = commitFile(t, dir, "b.txt", "two\n")
	pushGit(t, dir, "remote", "add", "origin", remote)
	return dir, a, b
}

// legacyRef uses the 64-hex segment layout kept for retry compatibility.
func legacyRef() string {
	return "refs/agentrepo/checkpoints/" + strings.Repeat("a", 64) + "/checkpoint-" + strings.Repeat("b", 64)
}

func TestPublishIdenticalRetrySucceeds(t *testing.T) {
	dir, a, _ := publishFixture(t)
	ctx := context.Background()
	ref := legacyRef()
	if err := Publish(ctx, dir, "origin", ref, a); err != nil {
		t.Fatalf("first publish: %v", err)
	}
	if err := Publish(ctx, dir, "origin", ref, a); err != nil {
		t.Fatalf("identical retry must succeed: %v", err)
	}
}

func TestPublishCreateOnlyRejectionIncludesGitStderr(t *testing.T) {
	dir, a, b := publishFixture(t)
	ctx := context.Background()
	ref := legacyRef()
	if err := Publish(ctx, dir, "origin", ref, a); err != nil {
		t.Fatalf("first publish: %v", err)
	}
	err := Publish(ctx, dir, "origin", ref, b)
	if err == nil {
		t.Fatal("create-only publish replaced an existing checkpoint ref")
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "git push: ") {
		t.Fatalf("error should name the push subcommand, got %q", msg)
	}
	if !strings.Contains(msg, "rejected") {
		t.Fatalf("error should carry git's rejection text, got %q", msg)
	}
}

func TestDiagnosticRedactsURLCredentials(t *testing.T) {
	got := diagnostic("fatal: unable to access 'https://user:secret@host/x.git/': denied\nsecond line")
	if strings.Contains(got, "secret") || strings.Contains(got, "user:") {
		t.Fatalf("credentials leaked: %q", got)
	}
	if !strings.Contains(got, "https://REDACTED@host/x.git/") || !strings.Contains(got, "second line") {
		t.Fatalf("redaction dropped context: %q", got)
	}
}

func TestDiagnosticIsBoundedAndValidUTF8(t *testing.T) {
	got := diagnostic(strings.Repeat("界", 600))
	if !utf8.ValidString(got) {
		t.Fatal("truncation split a multibyte character")
	}
	if !strings.Contains(got, " ... ") || utf8.RuneCountInString(got) > 400 {
		t.Fatalf("long diagnostic was not truncated: %d runes", utf8.RuneCountInString(got))
	}
	many := strings.Repeat("line\n", 50)
	if n := strings.Count(diagnostic(many), ";"); n > 8 {
		t.Fatalf("diagnostic kept %d lines, want at most 8", n)
	}
	if diagnostic("  \n ") != "" {
		t.Fatal("blank stderr must add nothing to the error")
	}
}

func TestSubcommandSkipsGlobalOptions(t *testing.T) {
	if got := subcommand([]string{"-c", "remote.origin.mirror=false", "push", "--no-follow-tags"}); got != "push" {
		t.Fatalf("subcommand = %q, want push", got)
	}
	if got := subcommand([]string{"rev-parse", "--verify"}); got != "rev-parse" {
		t.Fatalf("subcommand = %q, want rev-parse", got)
	}
}

func TestDiagnosticRedactsEchoedCredentials(t *testing.T) {
	secrets := []string{"hunter2", "ZmFrZXRva2Vu", "abcdef123456", "dXNlcjpwYXNz", "ghp_abcdefghijklmnopqrstuvwxyz0123456789"}
	inputs := []string{
		"fatal: unable to access 'https://user:hunter2@host/x.git/': denied",
		"fatal: unable to access 'https://host/x.git?access_token=ZmFrZXRva2Vu&v=1': denied",
		"error: Authorization: Basic dXNlcjpwYXNz",
		"remote: rejected password=hunter2 for host",
		"https://host/x?token=abcdef123456#frag",
		"push failed using ghp_abcdefghijklmnopqrstuvwxyz0123456789 credentials",
	}
	for _, in := range inputs {
		got := diagnostic(in)
		for _, secret := range secrets {
			if strings.Contains(got, secret) {
				t.Fatalf("secret %q leaked from %q: %q", secret, in, got)
			}
		}
		if !strings.Contains(got, "REDACTED") && !strings.Contains(in, "unable") {
			t.Fatalf("expected a redaction marker for %q, got %q", in, got)
		}
	}
}

// deepFixture builds a bare receiver whose ref lock paths exceed the Windows
// 260-character MAX_PATH limit. With receiverLongPaths the receiver repo opts in
// to long paths, which is the setting that lets the push complete.
func deepFixture(t *testing.T, receiverLongPaths bool) (dir, a string) {
	t.Helper()
	base, err := os.MkdirTemp("", "gc-deep-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(base) })
	nested := filepath.Join(base, "abcdefghijklmnopqrstuvwxyz0123456789abcdefghijklmnop")
	if err := os.MkdirAll(nested, 0700); err != nil {
		t.Fatal(err)
	}
	remote := filepath.Join(nested, "r.git")
	pushGit(t, nested, "init", "--bare", remote)
	if receiverLongPaths {
		pushGit(t, remote, "config", "core.longpaths", "true")
	}
	dir = filepath.Join(base, "w")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	pushGit(t, dir, "init")
	a = commitFile(t, dir, "a.txt", "one\n")
	pushGit(t, dir, "remote", "add", "origin", remote)
	return dir, a
}

func TestPublishDeepLocalRemoteWithLongPathsReceiver(t *testing.T) {
	dir, a := deepFixture(t, true)
	ctx := context.Background()
	ref := legacyRef()
	if err := Publish(ctx, dir, "origin", ref, a); err != nil {
		t.Fatalf("deep push must complete with a long-path receiver: %v", err)
	}
	if err := Publish(ctx, dir, "origin", ref, a); err != nil {
		t.Fatalf("identical retry after deep push must stay idempotent: %v", err)
	}
	if err := Verify(ctx, dir, "origin", ref, a); err != nil {
		t.Fatalf("remote checkpoint must verify after deep push: %v", err)
	}
}

func TestPublishDeepLocalRemoteWithoutLongPathsReportsGit(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("MAX_PATH limit applies to Windows ref locks")
	}
	dir, a := deepFixture(t, false)
	err := Publish(context.Background(), dir, "origin", legacyRef(), a)
	if err == nil {
		t.Fatal("expected the MAX_PATH ref lock failure without core.longpaths on the receiver")
	}
	if !strings.Contains(err.Error(), "Filename too long") {
		t.Fatalf("git's lock failure must reach the error text, got %q", err)
	}
}
