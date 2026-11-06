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
	secrets := []string{"hunter2", "ZmFrZXRva2Vu", "abcdef123456", "dXNlcjpwYXNz", "ghp_abcdefghijklmnopqrstuvwxyz0123456789", "ssw0rd", "pa/ss"}
	inputs := []string{
		"fatal: unable to access 'https://user:hunter2@host/x.git/': denied",
		"fatal: unable to access 'https://host/x.git?access_token=ZmFrZXRva2Vu&v=1': denied",
		"error: Authorization: Basic dXNlcjpwYXNz",
		"remote: rejected password=hunter2 for host",
		"https://host/x?token=abcdef123456#frag",
		"push failed using ghp_abcdefghijklmnopqrstuvwxyz0123456789 credentials",
		"fatal: unable to access 'https://user:p@ssw0rd@host/x.git/': denied",
		"fatal: unable to access 'https://user:pa/ss@host/x.git/': denied",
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
func deepFixture(t *testing.T, receiverLongPaths bool) (dir, remote, a string) {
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
	remote = filepath.Join(nested, "r.git")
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
	return dir, remote, a
}

func TestPublishDeepLocalRemoteWithLongPathsReceiver(t *testing.T) {
	dir, _, a := deepFixture(t, true)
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

// A receiver that never opted in to long paths must still accept a deep push, and the
// fetch/verify path must read the ref back correctly. Without the helper option,
// ls-remote reports a zero OID and fetch fails with "not our ref".
func TestPublishDeepLocalRemoteWithDefaultReceiverConfigSucceeds(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("MAX_PATH limit applies to Windows ref locks")
	}
	dir, remote, a := deepFixture(t, false)
	ctx := context.Background()
	ref := legacyRef()
	if err := Publish(ctx, dir, "origin", ref, a); err != nil {
		t.Fatalf("deep push without receiver config must succeed: %v", err)
	}
	if err := Publish(ctx, dir, "origin", ref, a); err != nil {
		t.Fatalf("identical retry must stay idempotent: %v", err)
	}
	if err := Verify(ctx, dir, "origin", ref, a); err != nil {
		t.Fatalf("remote checkpoint must verify: %v", err)
	}
	if err := Discard(ctx, dir, "origin", ref, a); err != nil {
		t.Fatalf("discard must remove the deep ref: %v", err)
	}
	// The temporary option must not be written to either repository.
	for _, repo := range []string{remote, dir} {
		cmd := exec.Command("git", "config", "--get", "core.longpaths")
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.Output(); err == nil {
			t.Fatalf("core.longpaths was persisted in %s: %q", repo, out)
		}
	}
}

// An explicit receiver setting of false is overridden for the push and fetch commands.
func TestPublishDeepLocalRemoteExplicitFalseReceiverSucceeds(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("MAX_PATH limit applies to Windows ref locks")
	}
	dir, remote, a := deepFixture(t, false)
	pushGit(t, remote, "config", "core.longpaths", "false")
	if err := Publish(context.Background(), dir, "origin", legacyRef(), a); err != nil {
		t.Fatalf("command-line option must override the receiver's false setting: %v", err)
	}
	if err := Verify(context.Background(), dir, "origin", legacyRef(), a); err != nil {
		t.Fatalf("verify after deep push: %v", err)
	}
}

// Git's stderr must still reach the error when the remote cannot be used.
func TestPublishMissingLocalRemoteReportsGitStderr(t *testing.T) {
	dir, remote, a := deepFixture(t, false)
	if err := os.RemoveAll(remote); err != nil {
		t.Fatal(err)
	}
	err := Publish(context.Background(), dir, "origin", legacyRef(), a)
	if err == nil {
		t.Fatal("publish to a removed remote must fail")
	}
	msg := err.Error()
	if !strings.HasPrefix(msg, "git push: ") || !strings.Contains(msg, "git repository") {
		t.Fatalf("error must name push and carry git's stderr, got %q", msg)
	}
}

// URL remotes keep Git's default helper commands; only local paths get the option.
func TestGitOptionsAddsHelperOnlyForLocalRemotes(t *testing.T) {
	dir, _, _ := publishFixture(t)
	ctx := context.Background()
	r := repository{dir: dir}
	local := strings.Join(remoteCommand(ctx, r, "origin", "receive-pack", "push"), " ")
	if !strings.Contains(local, "push --receive-pack=git -c core.longpaths=true receive-pack") {
		t.Fatalf("local remote must carry the helper option after push, got %q", local)
	}
	pushGit(t, dir, "remote", "set-url", "origin", "https://example.invalid/x.git")
	urlOpts := strings.Join(remoteCommand(ctx, r, "origin", "receive-pack", "push"), " ")
	if strings.Contains(urlOpts, "--receive-pack") || !strings.Contains(urlOpts, longPathsOption) {
		t.Fatalf("URL remote must keep the default helper, got %q", urlOpts)
	}
}
