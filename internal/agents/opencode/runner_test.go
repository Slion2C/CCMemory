package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	switch os.Getenv("OPENCODE_FAKE_MODE") {
	case "echo":
		envMap := map[string]string{}
		for _, entry := range os.Environ() {
			k, v, ok := strings.Cut(entry, "=")
			if ok && (strings.HasPrefix(k, "XDG_") || strings.HasPrefix(k, "OPENCODE_") || k == "KEEP_VAR") {
				envMap[k] = v
			}
		}
		payload, _ := json.Marshal(struct {
			Args []string          `json:"args"`
			Env  map[string]string `json:"env"`
		}{
			Args: os.Args[1:],
			Env:  envMap,
		})
		_, _ = os.Stdout.Write(payload)
		os.Exit(0)
	case "oversize":
		chunk := strings.Repeat("x", 4096)
		for i := 0; i < 4; i++ {
			_, _ = os.Stdout.WriteString(chunk)
		}
		os.Exit(0)
	case "fail":
		_, _ = fmt.Fprintln(os.Stderr, "\tHTTP 404 Not Found\x07\nsecond line")
		os.Exit(1)
	case "sleep":
		time.Sleep(10 * time.Second)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestExecRunnerInvokesStandaloneAndCapturesArgsEnv(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	home := filepath.Join(root, "data", "opencode")

	runner := ExecRunner{
		Bin: exe,
		Environ: func() []string {
			return append(os.Environ(),
				"OPENCODE_FAKE_MODE=echo",
				"KEEP_VAR=present",
				"OPENCODE_DB=/stale/db",
				"OPENCODE_CONFIG_DIR=/stale/cfg",
				"XDG_DATA_HOME=/stale/data",
			)
		},
	}

	out, err := runner.API(context.Background(), home, "GET", "/api/session?limit=10")
	if err != nil {
		t.Fatalf("API error: %v", err)
	}

	var got struct {
		Args []string          `json:"args"`
		Env  map[string]string `json:"env"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal echo output: %v (%s)", err, out)
	}

	wantArgs := []string{"api", "--standalone", "GET", "/api/session?limit=10"}
	if !slices.Equal(got.Args, wantArgs) {
		t.Fatalf("argv = %v, want %v", got.Args, wantArgs)
	}

	wantEnv := map[string]string{
		"XDG_DATA_HOME":   filepath.Join(root, "data"),
		"XDG_CONFIG_HOME": filepath.Join(root, "config"),
		"XDG_STATE_HOME":  filepath.Join(root, "state"),
		"XDG_CACHE_HOME":  filepath.Join(root, "cache"),
	}
	for k, want := range wantEnv {
		if got.Env[k] != want {
			t.Errorf("env[%s] = %q, want %q", k, got.Env[k], want)
		}
	}
	if _, ok := got.Env["OPENCODE_DB"]; ok {
		t.Errorf("OPENCODE_DB was not unset: %q", got.Env["OPENCODE_DB"])
	}
	if _, ok := got.Env["OPENCODE_CONFIG_DIR"]; ok {
		t.Errorf("OPENCODE_CONFIG_DIR was not unset: %q", got.Env["OPENCODE_CONFIG_DIR"])
	}
	if got.Env["KEEP_VAR"] != "present" {
		t.Errorf("KEEP_VAR = %q, want present", got.Env["KEEP_VAR"])
	}

	importOut, err := runner.ImportSession(context.Background(), home, filepath.Join(home, "pkg.json"), filepath.Join(root, "proj"))
	if err != nil {
		t.Fatalf("ExecRunner.ImportSession error: %v", err)
	}
	var importPayload struct {
		Args []string          `json:"args"`
		Env  map[string]string `json:"env"`
	}
	if err := json.Unmarshal(importOut, &importPayload); err != nil {
		t.Fatalf("decode fake import output: %v (raw=%q)", err, importOut)
	}
	wantImportArgs := []string{"--standalone", "session", "import", filepath.Join(home, "pkg.json"), "--directory", filepath.Join(root, "proj")}
	if !slices.Equal(importPayload.Args, wantImportArgs) {
		t.Fatalf("ImportSession args = %v, want %v", importPayload.Args, wantImportArgs)
	}
	if importPayload.Env["XDG_DATA_HOME"] != filepath.Join(root, "data") {
		t.Fatalf("ImportSession XDG_DATA_HOME = %q, want %q", importPayload.Env["XDG_DATA_HOME"], filepath.Join(root, "data"))
	}

	verOut, err := runner.Version(context.Background(), home)
	if err != nil {
		t.Fatalf("ExecRunner.Version error: %v", err)
	}
	var verPayload struct {
		Args []string `json:"args"`
	}
	if err := json.Unmarshal([]byte(verOut), &verPayload); err != nil {
		t.Fatalf("decode fake version output: %v (raw=%q)", err, verOut)
	}
	if !slices.Equal(verPayload.Args, []string{"--version"}) {
		t.Fatalf("Version args = %v, want [--version]", verPayload.Args)
	}
}

func TestExecRunnerStdoutCapAndErrors(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	t.Run("non_get_rejected", func(t *testing.T) {
		runner := ExecRunner{Bin: exe}
		for _, method := range []string{"POST", "DELETE", "PUT", ""} {
			if _, err := runner.API(context.Background(), t.TempDir(), method, "/api/session"); err == nil {
				t.Fatalf("expected error for method %q", method)
			}
		}
	})

	t.Run("stdout_cap", func(t *testing.T) {
		runner := ExecRunner{
			Bin:       exe,
			MaxOutput: 1024,
			Environ: func() []string {
				return append(os.Environ(), "OPENCODE_FAKE_MODE=oversize")
			},
		}
		_, err := runner.API(context.Background(), t.TempDir(), "GET", "/api/session")
		if err == nil || !strings.Contains(err.Error(), "上限") {
			t.Fatalf("got err = %v, want stdout cap error", err)
		}
	})

	t.Run("nonzero_exit_sanitized_stderr", func(t *testing.T) {
		runner := ExecRunner{
			Bin: exe,
			Environ: func() []string {
				return append(os.Environ(), "OPENCODE_FAKE_MODE=fail")
			},
		}
		_, err := runner.API(context.Background(), t.TempDir(), "GET", "/api/experimental/session/ses_1/export")
		if err == nil {
			t.Fatal("expected non-zero exit error")
		}
		if !strings.Contains(err.Error(), "HTTP 404 Not Found") {
			t.Fatalf("err = %q, missing stderr line", err.Error())
		}
		if strings.Contains(err.Error(), "second line") || strings.Contains(err.Error(), "\x07") {
			t.Fatalf("err leaked second line or control byte: %q", err.Error())
		}
	})

	t.Run("context_cancel", func(t *testing.T) {
		runner := ExecRunner{
			Bin: exe,
			Environ: func() []string {
				return append(os.Environ(), "OPENCODE_FAKE_MODE=sleep")
			},
		}
		ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
		defer cancel()
		start := time.Now()
		_, err := runner.API(ctx, t.TempDir(), "GET", "/api/session")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > 5*time.Second {
			t.Fatalf("cancellation took too long: %s", elapsed)
		}
	})
}
