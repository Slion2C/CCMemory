package main

import (
	"path/filepath"
	"testing"

	"agentrepo/internal/agentstate"
)

func TestAttachmentFlagsDefaultOffInEveryMode(t *testing.T) {
	for _, args := range [][]string{
		{"local", "--data-dir", t.TempDir()},
		{"hub", "--data-dir", t.TempDir()},
		{"runner", "--data-dir", t.TempDir(), "--hub-url", "http://127.0.0.1:9"},
		{"verify", "--data-dir", t.TempDir()},
		{"--data-dir", t.TempDir()},
	} {
		cfg, err := parseArgsOutput(args, discard())
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if cfg.AttachmentPolicy != nil {
			t.Fatalf("%v: AttachmentPolicy = %+v, want nil (v1)", args, cfg.AttachmentPolicy)
		}
	}
}

func TestAttachmentFlagsLocalAndRunnerRequireExplicitRoots(t *testing.T) {
	root := t.TempDir()
	second := t.TempDir()
	for _, kind := range []string{"local", "runner"} {
		args := []string{
			kind, "--data-dir", t.TempDir(),
			"--native-attachments-enabled",
			"--attachment-root", root,
			"--attachment-root", second,
			"--attachment-max-count", "3",
			"--attachment-total-bytes", "1000",
			"--attachment-file-bytes", "100",
			"--attachment-depth", "2",
		}
		if kind == "runner" {
			args = append(args, "--hub-url", "http://127.0.0.1:9")
		}
		cfg, err := parseArgsOutput(args, discard())
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		policy := cfg.AttachmentPolicy
		if policy == nil {
			t.Fatalf("%s: policy is nil", kind)
		}
		if policy.ReadOnly {
			t.Fatalf("%s: export-capable policy must not be read-only", kind)
		}
		if len(policy.AllowedRoots) != 2 || policy.AllowedRoots[0] != root || policy.AllowedRoots[1] != second {
			t.Fatalf("%s: roots = %v, want the two explicit roots", kind, policy.AllowedRoots)
		}
		if policy.MaxCount != 3 || policy.MaxTotalBytes != 1000 || policy.MaxFileBytes != 100 || policy.MaxDepth != 2 {
			t.Fatalf("%s: limits = %+v", kind, policy)
		}
	}
}

func TestAttachmentFlagsLocalDefaults(t *testing.T) {
	root := t.TempDir()
	cfg, err := parseArgsOutput([]string{"local", "--data-dir", t.TempDir(), "--native-attachments-enabled", "--attachment-root", root}, discard())
	if err != nil {
		t.Fatal(err)
	}
	policy := cfg.AttachmentPolicy
	if policy == nil {
		t.Fatal("policy is nil")
	}
	if policy.MaxCount != agentstate.DefaultMaxAttachments ||
		policy.MaxTotalBytes != agentstate.DefaultMaxAttachmentTotalBytes ||
		policy.MaxFileBytes != agentstate.DefaultMaxAttachmentFileBytes ||
		policy.MaxDepth != agentstate.DefaultMaxAttachmentDepth {
		t.Fatalf("defaults = %+v", policy)
	}
}

func TestAttachmentFlagsHubAndVerifyAreReadOnlyWithoutRoots(t *testing.T) {
	for _, kind := range []string{"hub", "verify"} {
		args := []string{kind, "--data-dir", t.TempDir(), "--native-attachments-enabled", "--attachment-max-count", "7"}
		cfg, err := parseArgsOutput(args, discard())
		if err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
		policy := cfg.AttachmentPolicy
		if policy == nil {
			t.Fatalf("%s: policy is nil", kind)
		}
		if !policy.ReadOnly {
			t.Fatalf("%s: reader policy must be read-only", kind)
		}
		if len(policy.AllowedRoots) != 0 {
			t.Fatalf("%s: reader must not have a source root: %v", kind, policy.AllowedRoots)
		}
		if policy.MaxCount != 7 {
			t.Fatalf("%s: limits were not applied: %+v", kind, policy)
		}
	}
}

func TestAttachmentFlagsRejectInvalidCombinations(t *testing.T) {
	cases := []struct {
		name string
		args []string
	}{
		{"local without root", []string{"local", "--data-dir", t.TempDir(), "--native-attachments-enabled"}},
		{"runner without root", []string{"runner", "--data-dir", t.TempDir(), "--hub-url", "http://127.0.0.1:9", "--native-attachments-enabled"}},
		{"relative root", []string{"local", "--data-dir", t.TempDir(), "--native-attachments-enabled", "--attachment-root", filepath.Join("relative", "root")}},
		{"root without enable", []string{"local", "--data-dir", t.TempDir(), "--attachment-root", t.TempDir()}},
		{"limit without enable", []string{"local", "--data-dir", t.TempDir(), "--attachment-max-count", "4"}},
		{"negative count", []string{"local", "--data-dir", t.TempDir(), "--native-attachments-enabled", "--attachment-root", t.TempDir(), "--attachment-max-count", "-1"}},
		{"negative file bytes", []string{"local", "--data-dir", t.TempDir(), "--native-attachments-enabled", "--attachment-root", t.TempDir(), "--attachment-file-bytes", "-1"}},
		{"negative depth", []string{"local", "--data-dir", t.TempDir(), "--native-attachments-enabled", "--attachment-root", t.TempDir(), "--attachment-depth", "-1"}},
		{"file over total", []string{"local", "--data-dir", t.TempDir(), "--native-attachments-enabled", "--attachment-root", t.TempDir(), "--attachment-total-bytes", "10", "--attachment-file-bytes", "20"}},
		{"hub root flag", []string{"hub", "--data-dir", t.TempDir(), "--native-attachments-enabled", "--attachment-root", t.TempDir()}},
		{"verify root flag", []string{"verify", "--data-dir", t.TempDir(), "--native-attachments-enabled", "--attachment-root", t.TempDir()}},
		{"backup enable flag", []string{"backup", "--data-dir", t.TempDir(), "--out", "snapshot.db", "--native-attachments-enabled"}},
		{"code-reclaim enable flag", []string{"code-reclaim", "--data-dir", t.TempDir(), "--native-attachments-enabled"}},
		{"non decimal count", []string{"local", "--data-dir", t.TempDir(), "--native-attachments-enabled", "--attachment-root", t.TempDir(), "--attachment-max-count", "0x10"}},
	}
	for _, tc := range cases {
		if _, err := parseArgsOutput(tc.args, discard()); err == nil {
			t.Fatalf("%s: parser accepted %v", tc.name, tc.args)
		}
	}
}

func TestAttachmentCountIsBaseTen(t *testing.T) {
	cfg, err := parseArgsOutput([]string{"local", "--data-dir", t.TempDir(), "--native-attachments-enabled", "--attachment-root", t.TempDir(), "--attachment-max-count", "010"}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AttachmentPolicy.MaxCount != 10 {
		t.Fatalf("max count = %d, want decimal 10", cfg.AttachmentPolicy.MaxCount)
	}
}

func TestAttachmentZeroLimitsResolveToDefaults(t *testing.T) {
	cfg, err := parseArgsOutput([]string{
		"local", "--data-dir", t.TempDir(), "--native-attachments-enabled", "--attachment-root", t.TempDir(),
		"--attachment-max-count", "0", "--attachment-total-bytes", "0", "--attachment-file-bytes", "0", "--attachment-depth", "0",
	}, discard())
	if err != nil {
		t.Fatal(err)
	}
	policy := cfg.AttachmentPolicy
	if policy.MaxCount != agentstate.DefaultMaxAttachments ||
		policy.MaxTotalBytes != agentstate.DefaultMaxAttachmentTotalBytes ||
		policy.MaxFileBytes != agentstate.DefaultMaxAttachmentFileBytes ||
		policy.MaxDepth != agentstate.DefaultMaxAttachmentDepth {
		t.Fatalf("zero limits = %+v, want the documented defaults", policy)
	}
}
