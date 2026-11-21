package handoffadapter

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func buildInternalFakeOpenCode(t *testing.T) string {
	t.Helper()
	const src = `package main
import (
	"fmt"
	"os"
	"strings"
	"time"
)
func main() {
	switch os.Getenv("FAKE_OPENCODE_MODE") {
	case "sleep":
		time.Sleep(5 * time.Second)
	case "oversize":
		line := fmt.Sprintf("{\"type\":\"text\",\"sessionID\":\"ses_fork\",\"part\":{\"type\":\"text\",\"text\":%q}}\n", strings.Repeat("x", 1024))
		for i := 0; i < 4; i++ {
			fmt.Print(line)
		}
	}
}
`
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module fakeopencodeint\n\ngo 1.25\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	name := "opencode"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin := filepath.Join(dir, name)
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fake opencode: %v\n%s", err, out)
	}
	return bin
}

func TestOpenCodeSourceImplementsSharedNativeStore(t *testing.T) {
	src := &opencodeSourceNative{}
	var iface SourceNative = src
	withoutCut, ok := iface.(SourceNativeWithoutCut)
	if !ok {
		t.Fatal("opencodeSourceNative must implement SourceNativeWithoutCut")
	}
	if !withoutCut.SharedNativeStore() {
		t.Fatal("SharedNativeStore() = false, want true")
	}
}

func TestOpenCodeSourceNativeErrorKinds(t *testing.T) {
	bin := buildInternalFakeOpenCode(t)
	home := t.TempDir()
	cwd := t.TempDir()

	t.Run("timeout_maps_to_NativeTimeout", func(t *testing.T) {
		src := &opencodeSourceNative{opencodeNative{cfg: OpenCodeConfig{
			Bin: bin, Home: home, Timeout: 120 * time.Millisecond,
			Environ: func() []string { return []string{"FAKE_OPENCODE_MODE=sleep"} },
		}}}
		_, err := src.RunSummaryTurn(context.Background(), SummaryTurn{
			Home: home, CWD: cwd, SessionID: "ses_timeout01",
			Skill: []byte("# skill"), Timeout: 120 * time.Millisecond,
		})
		if kind, ok := nativeKind(err); !ok || kind != NativeTimeout {
			t.Fatalf("err = %v (kind=%q, ok=%v), want NativeTimeout", err, kind, ok)
		}
	})

	t.Run("oversize_maps_to_NativeOutputLimit", func(t *testing.T) {
		src := &opencodeSourceNative{opencodeNative{cfg: OpenCodeConfig{
			Bin: bin, Home: home, MaxOutput: 512,
			Environ: func() []string { return []string{"FAKE_OPENCODE_MODE=oversize"} },
		}}}
		_, err := src.RunSummaryTurn(context.Background(), SummaryTurn{
			Home: home, CWD: cwd, SessionID: "ses_oversize01",
			Skill: []byte("# skill"), MaxOutput: 512,
		})
		if kind, ok := nativeKind(err); !ok || kind != NativeOutputLimit {
			t.Fatalf("err = %v (kind=%q, ok=%v), want NativeOutputLimit", err, kind, ok)
		}
	})

	t.Run("unavailable_maps_to_NativeUnavailable", func(t *testing.T) {
		src := &opencodeSourceNative{opencodeNative{cfg: OpenCodeConfig{
			Bin: "/nonexistent/opencode-binary-does-not-exist", Home: home,
		}}}
		_, err := src.RunSummaryTurn(context.Background(), SummaryTurn{
			Home: home, CWD: cwd, SessionID: "ses_unavail01",
			Skill: []byte("# skill"),
		})
		if kind, ok := nativeKind(err); !ok || kind != NativeUnavailable {
			t.Fatalf("err = %v (kind=%q, ok=%v), want NativeUnavailable", err, kind, ok)
		}
		var ne *NativeError
		if !errors.As(err, &ne) {
			t.Fatalf("expected *NativeError, got %T", err)
		}
	})
}
