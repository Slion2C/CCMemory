package runner

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestDeviceIDStaysAndRuntimeIDRotates(t *testing.T) {
	dir := t.TempDir()
	const canary = "CANARY-SECRET-identity-9f3a"
	if err := os.WriteFile(filepath.Join(dir, "credentials.json"), []byte(canary), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".codex", "auth.json"), []byte(canary), 0o600); err != nil {
		t.Fatal(err)
	}

	first, runtimeA, err := LoadOrCreate(dir)
	if err != nil {
		t.Fatal(err)
	}
	second, runtimeB, err := LoadOrCreate(dir)
	if err != nil {
		t.Fatal(err)
	}
	if first.DeviceID == "" || first.DeviceID != second.DeviceID {
		t.Fatalf("device id changed: %q %q", first.DeviceID, second.DeviceID)
	}
	if runtimeA == "" || runtimeA == runtimeB {
		t.Fatalf("runtime id did not rotate: %q %q", runtimeA, runtimeB)
	}
	if strings.HasPrefix(runtimeA, "dev_") || !strings.HasPrefix(first.DeviceID, "dev_") || !strings.HasPrefix(runtimeA, "rt_") {
		t.Fatalf("id prefixes: device %q runtime %q", first.DeviceID, runtimeA)
	}

	body, err := os.ReadFile(filepath.Join(dir, "runner", "device.json"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	if strings.Contains(text, canary) || strings.Contains(text, runtimeA) || strings.Contains(text, runtimeB) {
		t.Fatalf("device file leaked a runtime id or credential: %s", text)
	}
	if !strings.Contains(text, first.DeviceID) {
		t.Fatalf("device file = %s", text)
	}
	info, err := os.Stat(filepath.Join(dir, "runner", "device.json"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("perm = %o", info.Mode().Perm())
	}

	first.Token = "ard_test"
	first.Name = "书房"
	if err := Save(dir, first); err != nil {
		t.Fatal(err)
	}
	loaded, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.DeviceID != first.DeviceID || loaded.Token != "ard_test" || loaded.Name != "书房" {
		t.Fatalf("reloaded = %+v", loaded)
	}
	if !HasToken(dir) {
		t.Fatal("expected a stored token")
	}
}

func TestMissingIdentityIsNotAToken(t *testing.T) {
	if HasToken(t.TempDir()) {
		t.Fatal("missing file looked like a token")
	}
}
