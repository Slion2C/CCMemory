package main

import (
	"errors"
	"testing"
	"time"

	app "agentrepo/internal/app"
	"agentrepo/internal/content"
)

func TestUploadFlagDefaultsForHubAndLocal(t *testing.T) {
	for _, args := range [][]string{
		{"hub", "--data-dir", t.TempDir()},
		{"local", "--data-dir", t.TempDir()},
		{"--data-dir", t.TempDir()},
	} {
		cfg, err := parseArgsOutput(args, discard())
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if cfg.UploadPolicy == nil {
			t.Fatalf("%v: UploadPolicy is nil, want the default policy", args)
		}
		if got := *cfg.UploadPolicy; got != content.DefaultUploadPolicy() {
			t.Fatalf("%v: policy = %+v, want %+v", args, got, content.DefaultUploadPolicy())
		}
	}
}

func TestUploadFlagCustomValuesIncludingDisabledGlobalCap(t *testing.T) {
	cfg, err := parseArgsOutput([]string{
		"hub", "--data-dir", t.TempDir(),
		"--upload-idle-ttl", "2h",
		"--upload-absolute-ttl", "48h",
		"--upload-device-bytes", "1048576",
		"--upload-device-count", "4",
		"--upload-global-bytes", "0",
	}, discard())
	if err != nil {
		t.Fatal(err)
	}
	want := content.UploadPolicy{
		IdleTTL:          2 * time.Hour,
		AbsoluteTTL:      48 * time.Hour,
		DeviceMaxBytes:   1 << 20,
		DeviceMaxUploads: 4,
		GlobalMaxBytes:   0,
	}
	if cfg.UploadPolicy == nil || *cfg.UploadPolicy != want {
		t.Fatalf("policy = %+v, want %+v", cfg.UploadPolicy, want)
	}
}

func TestUploadFlagNumbersAreBaseTen(t *testing.T) {
	cfg, err := parseArgsOutput([]string{
		"local", "--data-dir", t.TempDir(),
		"--upload-device-bytes", "010",
		"--upload-device-count", "032",
	}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.UploadPolicy.DeviceMaxBytes != 10 || cfg.UploadPolicy.DeviceMaxUploads != 32 {
		t.Fatalf("leading zeros must be decimal, got bytes=%d count=%d", cfg.UploadPolicy.DeviceMaxBytes, cfg.UploadPolicy.DeviceMaxUploads)
	}
	for _, raw := range []string{"0x10", "16GiB"} {
		if _, err := parseArgsOutput([]string{"local", "--data-dir", t.TempDir(), "--upload-device-bytes", raw}, discard()); err == nil {
			t.Fatalf("--upload-device-bytes %q must fail", raw)
		}
	}
}

func TestUploadFlagRejectsInvalidValues(t *testing.T) {
	cases := []struct {
		name          string
		args          []string
		policyRejects bool // true when the value parses but content.UploadPolicy rejects it
	}{
		{"zero idle ttl", []string{"--upload-idle-ttl", "0s"}, true},
		{"negative idle ttl", []string{"--upload-idle-ttl=-1h"}, true},
		{"zero absolute ttl", []string{"--upload-absolute-ttl", "0"}, true},
		{"negative absolute ttl", []string{"--upload-absolute-ttl=-24h"}, true},
		{"zero device bytes", []string{"--upload-device-bytes", "0"}, true},
		{"negative device bytes", []string{"--upload-device-bytes=-1"}, true},
		{"zero device count", []string{"--upload-device-count", "0"}, true},
		{"negative device count", []string{"--upload-device-count=-3"}, true},
		{"negative global bytes", []string{"--upload-global-bytes=-1"}, true},
		{"day suffix is not a Go duration", []string{"--upload-absolute-ttl", "7d"}, false},
	}
	for _, tc := range cases {
		args := append([]string{"hub", "--data-dir", t.TempDir()}, tc.args...)
		_, err := parseArgsOutput(args, discard())
		if err == nil {
			t.Fatalf("%s: parser accepted %v", tc.name, tc.args)
		}
		if tc.policyRejects && !errors.Is(err, content.ErrUploadPolicyInvalid) {
			t.Fatalf("%s: error = %v, want ErrUploadPolicyInvalid", tc.name, err)
		}
	}
}

func TestUploadFlagsRejectedOutsideHubAndLocal(t *testing.T) {
	for _, kind := range []string{"runner", "runner-stop", "code-reclaim", "backup", "verify"} {
		args := []string{kind, "--data-dir", t.TempDir(), "--upload-idle-ttl", "1h"}
		if kind == "backup" {
			args = append(args, "--out", "snapshot.db")
		}
		if _, err := parseArgsOutput(args, discard()); err == nil {
			t.Fatalf("%s accepted an upload flag", kind)
		}
	}
}

func TestOtherModesCarryNoUploadPolicy(t *testing.T) {
	cfg, err := parseArgsOutput([]string{"runner", "--data-dir", t.TempDir(), "--hub-url", "http://127.0.0.1:9"}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Kind != app.Runner || cfg.UploadPolicy != nil {
		t.Fatalf("runner cfg = %+v, want no upload policy", cfg)
	}
}
