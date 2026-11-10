package gitcheckpoint

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLocalLongPathsCaptureAndIntegrate(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows MAX_PATH regression")
	}
	for _, operation := range []string{"capture", "integrate", "pin"} {
		t.Run(operation, func(t *testing.T) {
			dir, base, _ := publishFixture(t)
			pushGit(t, dir, "config", "core.longpaths", "false")
			pushGit(t, dir, "config", "core.autocrlf", "false")
			pushGit(t, dir, "checkout", "--detach", base)
			name := "long"
			for len(filepath.Join(dir, name, "file.txt")) < 280 {
				name = filepath.Join(name, "abcdefghij")
			}
			name = filepath.Join(name, "file.txt")
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, name), []byte("long content\n"), 0600); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			switch operation {
			case "capture":
				index, err := os.ReadFile(filepath.Join(dir, ".git", "index"))
				if err != nil {
					t.Fatal(err)
				}
				snap, err := Capture(ctx, dir)
				if err != nil {
					t.Fatal(err)
				}
				if got := pushGit(t, dir, "-c", longPathsOption, "show", snap.Commit+":"+filepath.ToSlash(name)); got != "long content" {
					t.Fatal(got)
				}
				after, _ := os.ReadFile(filepath.Join(dir, ".git", "index"))
				if string(index) != string(after) {
					t.Fatal("capture changed real index")
				}
			case "integrate":
				pushGit(t, dir, "-c", longPathsOption, "add", "--", name)
				pushGit(t, dir, "-c", "user.name=T", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", "commit", "-m", "long path")
				incoming := pushGit(t, dir, "rev-parse", "HEAD")
				pushGit(t, dir, "-c", longPathsOption, "checkout", "--detach", base)
				receipt := filepath.Join(t.TempDir(), "receipt.json")
				got, err := Integrate(ctx, dir, receipt, incoming)
				if err != nil || got.Status != "merged" {
					t.Fatalf("integration=%+v error=%v", got, err)
				}
				if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(b) != "long content\n" {
					t.Fatalf("missing incoming bytes: %q %v", b, err)
				}
			case "pin":
				deep := dir
				for len(deep) < 185 {
					deep = filepath.Join(deep, "abcdefghij")
				}
				if err := os.MkdirAll(deep, 0700); err != nil {
					t.Fatal(err)
				}
				pushGit(t, deep, "init")
				// A short TEMP alias can expand beyond MAX_PATH even for the
				// fixture's object filenames. Seed with long paths enabled, then
				// disable them before exercising the production pin operations.
				pushGit(t, deep, "config", "core.longpaths", "true")
				head := commitFile(t, deep, "a", "base")
				pushGit(t, deep, "config", "core.longpaths", "false")
				manifest := strings.Repeat("c", 64)
				if err := Pin(ctx, deep, manifest, head); err != nil {
					t.Fatal(err)
				}
				if err := ReleasePin(ctx, deep, manifest, head); err != nil {
					t.Fatal(err)
				}
				if got := pushGit(t, deep, "config", "--local", "--get", "core.longpaths"); got != "false" {
					t.Fatalf("pin persisted option: %s", got)
				}
				if err := ReleasePin(ctx, deep, manifest, head); err != nil {
					t.Fatal(err)
				}
			}
			if got := pushGit(t, dir, "config", "--local", "--get", "core.longpaths"); got != "false" {
				t.Fatalf("persisted option: %s", got)
			}
		})
	}
}

func TestPublishDeepFileURLRemote(t *testing.T) {
	dir, remote, a := deepFixture(t, false)
	spaced := filepath.Join(filepath.Dir(remote), "r space.git")
	if err := os.Rename(remote, spaced); err != nil {
		t.Fatal(err)
	}
	remote = spaced
	path := filepath.ToSlash(remote)
	if filepath.VolumeName(remote) != "" {
		path = "/" + path
	}
	address := (&url.URL{Scheme: "file", Path: path}).String()
	pushGit(t, dir, "remote", "set-url", "origin", address)
	pushGit(t, remote, "config", "core.longpaths", "false")
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if err := Publish(ctx, dir, "origin", legacyRef(), a); err != nil {
			t.Fatalf("publish #%d: %v", i, err)
		}
	}
	if err := Verify(ctx, dir, "origin", legacyRef(), a); err != nil {
		t.Fatal(err)
	}
	if err := Discard(ctx, dir, "origin", legacyRef(), a); err != nil {
		t.Fatal(err)
	}
	if got := pushGit(t, remote, "config", "--local", "--get", "core.longpaths"); got != "false" {
		t.Fatal("remote config changed", got)
	}
	pushGit(t, dir, "config", "protocol.file.allow", "never")
	if err := Publish(ctx, dir, "origin", legacyRef(), a); err == nil || !strings.Contains(err.Error(), "not allowed") {
		t.Fatalf("file transport policy bypassed: %v", err)
	}
}

func TestRemoteCommandUsesTransportDirection(t *testing.T) {
	dir, _, _ := publishFixture(t)
	pushGit(t, dir, "remote", "set-url", "--push", "origin", "ssh://git@example.invalid/x.git")
	r := repository{dir: dir}
	ctx := context.Background()
	push := strings.Join(remoteCommand(ctx, r, "origin", "receive-pack", "push"), " ")
	fetch := strings.Join(remoteCommand(ctx, r, "origin", "upload-pack", "fetch"), " ")
	if strings.Contains(push, "--receive-pack") {
		t.Fatalf("local fetch URL changed SSH push helper: %s", push)
	}
	if !strings.Contains(fetch, "--upload-pack=git -c core.longpaths=true upload-pack") {
		t.Fatalf("local fetch helper missing: %s", fetch)
	}
	pushGit(t, dir, "remote", "set-url", "origin", "https://example.invalid/x.git")
	pushGit(t, dir, "config", "--unset-all", "remote.origin.pushurl")
	local := filepath.Join(t.TempDir(), "local.git")
	pushGit(t, dir, "init", "--bare", local)
	pushGit(t, dir, "remote", "set-url", "--push", "origin", local)
	push = strings.Join(remoteCommand(ctx, r, "origin", "receive-pack", "push"), " ")
	fetch = strings.Join(remoteCommand(ctx, r, "origin", "upload-pack", "fetch"), " ")
	if !strings.Contains(push, "--receive-pack=git -c core.longpaths=true receive-pack") || strings.Contains(fetch, "--upload-pack") {
		t.Fatalf("wrong direction: push=%s fetch=%s", push, fetch)
	}
}
