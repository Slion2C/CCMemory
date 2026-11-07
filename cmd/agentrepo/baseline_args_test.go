package main

import (
	"context"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	app "agentrepo/internal/app"
)

func TestBaselineTasksParseListDefault(t *testing.T) {
	// These sentinels must never be consulted by the offline command. If the
	// generic parser ran, it would default the data directory from the home and
	// read the Hub password and origins here.
	home := filepath.Join(t.TempDir(), "sentinel-home")
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, "claude"))
	t.Setenv("AGENTREPO_ADMIN_PASSWORD", "from-env")
	t.Setenv("AGENTREPO_PUBLIC_ORIGIN", "https://env.example")

	before, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfg, err := parseArgsOutput([]string{"baseline-tasks", "--data-dir", dir}, discard())
	if err != nil {
		t.Fatal(err)
	}
	after, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatalf("parser changed the working directory: %q -> %q", before, after)
	}
	if cfg.Kind != app.BaselineTasks {
		t.Fatalf("kind = %q, want %q", cfg.Kind, app.BaselineTasks)
	}
	req := cfg.BaselineAdmin
	if req == nil || req.Action != app.BaselineAdminList {
		t.Fatalf("request = %+v, want the default list action", req)
	}
	if req.LineageID != "" || req.ExpectedCheckpointID != "" ||
		req.ExpectedLedgerFingerprint != "" || req.ExpectedTaskSHA256 != "" {
		t.Fatalf("list request carried expected values: %+v", req)
	}
	if cfg.DataDir != dir {
		t.Fatalf("data dir = %q, want the explicit %q", cfg.DataDir, dir)
	}
	if cfg.Port != 0 || cfg.CodexHome != "" || cfg.ClaudeHome != "" ||
		cfg.AdminPassword != "" || len(cfg.PublicOrigins) != 0 {
		t.Fatalf("offline command resolved server defaults: %+v", cfg)
	}
}

func TestBaselineTasksParseDiscard(t *testing.T) {
	dir := t.TempDir()
	sha := strings.Repeat("ab", 32)
	cfg, err := parseArgsOutput([]string{
		"baseline-tasks", "--data-dir", dir, "--discard",
		"--lineage", "lin-1",
		"--expected-checkpoint", "cp-1",
		"--expected-ledger", sha,
		"--expected-task-sha256", sha,
	}, discard())
	if err != nil {
		t.Fatal(err)
	}
	req := cfg.BaselineAdmin
	if cfg.Kind != app.BaselineTasks || req == nil || req.Action != app.BaselineAdminDiscard {
		t.Fatalf("cfg = %+v request = %+v", cfg.Kind, req)
	}
	if req.LineageID != "lin-1" || req.ExpectedCheckpointID != "cp-1" ||
		req.ExpectedLedgerFingerprint != sha || req.ExpectedTaskSHA256 != sha {
		t.Fatalf("request = %+v", req)
	}

	// "absent" is the explicit marker for a lineage that had no ledger.
	absent, err := parseArgsOutput([]string{
		"baseline-tasks", "--data-dir", dir, "--discard",
		"--lineage", "lin-1",
		"--expected-checkpoint", "cp-1",
		"--expected-ledger", "absent",
		"--expected-task-sha256", sha,
	}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if absent.BaselineAdmin.ExpectedLedgerFingerprint != "absent" {
		t.Fatalf("absent ledger = %q", absent.BaselineAdmin.ExpectedLedgerFingerprint)
	}
}

func TestBaselineTasksParseRequiresEveryDiscardValue(t *testing.T) {
	dir := t.TempDir()
	sha := strings.Repeat("ab", 32)
	valid := []string{
		"baseline-tasks", "--data-dir", dir, "--discard",
		"--lineage", "lin-1",
		"--expected-checkpoint", "cp-1",
		"--expected-ledger", "absent",
		"--expected-task-sha256", sha,
	}
	if _, err := parseArgsOutput(valid, discard()); err != nil {
		t.Fatalf("complete discard request was rejected: %v", err)
	}
	for _, name := range []string{"--lineage", "--expected-checkpoint", "--expected-ledger", "--expected-task-sha256"} {
		t.Run(name, func(t *testing.T) {
			if _, err := parseArgsOutput(withoutBaselineFlag(valid, name), discard()); err == nil {
				t.Fatalf("discard without %s was accepted", name)
			}
		})
	}
	// A flag whose value is missing is a parse error too.
	if _, err := parseArgsOutput([]string{"baseline-tasks", "--data-dir", dir, "--discard", "--lineage"}, discard()); err == nil {
		t.Fatal("a discard flag without a value was accepted")
	}
	// The listing action must not accept any discard expectation.
	for _, extra := range [][]string{
		{"--lineage", "lin-1"},
		{"--expected-checkpoint", "cp-1"},
		{"--expected-ledger", "absent"},
		{"--expected-task-sha256", sha},
	} {
		args := append([]string{"baseline-tasks", "--data-dir", dir}, extra...)
		if _, err := parseArgsOutput(args, discard()); err == nil {
			t.Fatalf("list accepted %v", extra)
		}
	}
}

func TestBaselineTasksParseRejectsUnknownAndInvalidInput(t *testing.T) {
	dir := t.TempDir()
	sha := strings.Repeat("ab", 32)
	discardArgs := func(ledger, taskSHA string) []string {
		return []string{
			"baseline-tasks", "--data-dir", dir, "--discard",
			"--lineage", "lin-1",
			"--expected-checkpoint", "cp-1",
			"--expected-ledger", ledger,
			"--expected-task-sha256", taskSHA,
		}
	}
	cases := []struct {
		name string
		args []string
	}{
		{"unknown force flag", []string{"baseline-tasks", "--data-dir", dir, "--force"}},
		{"server flag", []string{"baseline-tasks", "--data-dir", dir, "--port", "0"}},
		{"positional argument", []string{"baseline-tasks", "--data-dir", dir, "discard"}},
		{"missing data dir", []string{"baseline-tasks"}},
		{"empty data dir", []string{"baseline-tasks", "--data-dir="}},
		{"relative data dir", []string{"baseline-tasks", "--data-dir", filepath.Join("relative", "data")}},
		{"short task sha", discardArgs("absent", strings.Repeat("a", 63))},
		{"non-hex task sha", discardArgs("absent", strings.Repeat("z", 64))},
		{"uppercase task sha", discardArgs("absent", strings.Repeat("A", 64))},
		{"invalid ledger", discardArgs("not-a-ledger", sha)},
		{"uppercase ledger", discardArgs(strings.Repeat("AB", 32), sha)},
		{"discard disabled with lineage", []string{"baseline-tasks", "--data-dir", dir, "--discard=false", "--lineage", "lin-1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := parseArgsOutput(tc.args, discard()); err == nil {
				t.Fatalf("%v was accepted", tc.args)
			}
		})
	}
	// An unknown command must still be reported as such by the regular parser.
	if _, err := parseArgsOutput([]string{"baseline-task", "--data-dir", dir}, discard()); err == nil || !strings.Contains(err.Error(), "未知命令") {
		t.Fatalf("unknown command error = %v", err)
	}
}

func TestBaselineTasksHelp(t *testing.T) {
	out := discard()
	_, err := parseArgsOutput([]string{"baseline-tasks", "-h"}, out)
	if !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("help error = %v, want flag.ErrHelp", err)
	}
	usage := out.String()
	if !strings.Contains(usage, "baseline-tasks") || !strings.Contains(usage, "--data-dir") ||
		!strings.Contains(usage, "--discard") || !strings.Contains(usage, "--expected-task-sha256") {
		t.Fatalf("usage did not describe the command: %q", usage)
	}
}

// The command is executed in-process only. No fake child process or executable
// is needed: the CLI is the parser plus app.Run, and main maps any returned
// error to a nonzero exit.
func TestBaselineTasksCommandRunsInProcess(t *testing.T) {
	dir := t.TempDir()
	cfg, err := parseArgsOutput([]string{"baseline-tasks", "--data-dir", dir}, discard())
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	cfg.Output = &out
	if err := app.Run(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out.String()); got != "[]" {
		t.Fatalf("empty data directory output = %q, want []", got)
	}

	missing := filepath.Join(t.TempDir(), "missing-data-dir")
	cfg, err = parseArgsOutput([]string{"baseline-tasks", "--data-dir", missing}, discard())
	if err != nil {
		t.Fatal(err)
	}
	out.Reset()
	cfg.Output = &out
	if err := app.Run(context.Background(), cfg); err == nil {
		t.Fatal("a missing data directory must return an error for main to exit nonzero")
	}
	if out.Len() != 0 {
		t.Fatalf("a failed command wrote output: %q", out.String())
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the command created the missing data directory: %v", err)
	}
}

// withoutBaselineFlag removes a flag and its value from args.
func withoutBaselineFlag(args []string, name string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if args[i] == name {
			i++ // skip the value as well
			continue
		}
		out = append(out, args[i])
	}
	return out
}
