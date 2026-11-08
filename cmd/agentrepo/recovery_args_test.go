package main

import "testing"

// Recovery verification is a Hub-only capability. The flag must exist for hub,
// default off, and be rejected as an unknown flag in every other mode so a
// local, runner or verify process cannot silently enable it.
func TestRecoveryVerificationFlagIsHubOnly(t *testing.T) {
	t.Setenv("AGENTREPO_ADMIN_PASSWORD", "")

	defaults, err := parseArgsOutput([]string{"hub", "--data-dir", t.TempDir()}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if defaults.RecoveryVerificationEnabled {
		t.Fatal("hub enabled recovery verification by default")
	}

	enabled, err := parseArgsOutput([]string{"hub", "--data-dir", t.TempDir(), "--recovery-verification-enabled"}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if !enabled.RecoveryVerificationEnabled {
		t.Fatal("hub did not read --recovery-verification-enabled")
	}

	explicitOff, err := parseArgsOutput([]string{"hub", "--data-dir", t.TempDir(), "--recovery-verification-enabled=false"}, discard())
	if err != nil {
		t.Fatal(err)
	}
	if explicitOff.RecoveryVerificationEnabled {
		t.Fatal("--recovery-verification-enabled=false enabled the switch")
	}

	for _, kind := range []string{"local", "runner", "verify"} {
		args := []string{kind, "--data-dir", t.TempDir()}
		if kind == "runner" {
			args = append(args, "--hub-url", "http://127.0.0.1:9")
		}
		args = append(args, "--recovery-verification-enabled")
		if _, err := parseArgsOutput(args, discard()); err == nil {
			t.Fatalf("%s accepted the hub-only recovery flag", kind)
		}
	}
}
