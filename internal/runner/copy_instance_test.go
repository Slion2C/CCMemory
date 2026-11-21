package runner

import (
	"os"
	"path/filepath"
	"testing"

	"agentrepo/internal/sessions"
)

// A materialized session's file is a rebuildable cache: replacing it (delete,
// recreate, atomic rename) changes its OS identity, so the copy identity must be
// the stable session key. Every other session keeps the native file identity.
func TestCopyInstanceIDUsesStableKeyForDerivedSessions(t *testing.T) {
	derived := sessions.Session{Key: "native-key-1", Agent: "opencode", ID: "ses_1", Derived: true}
	got, err := CopyInstanceID(derived)
	if err != nil || got != derived.Key {
		t.Fatalf("derived instance = %q, %v; want key %q", got, err, derived.Key)
	}

	file := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(file, []byte(`{"type":"user"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	native := sessions.Session{Key: "native-key-2", Agent: "claude", ID: "uuid", File: file}
	first, err := CopyInstanceID(native)
	if err != nil || first == "" || first == native.Key {
		t.Fatalf("native instance = %q, %v", first, err)
	}
	// Replacing the file changes the identity; this is exactly why a derived
	// cache cannot carry a copy identity.
	replacement := filepath.Join(filepath.Dir(file), "replacement.jsonl")
	if err := os.WriteFile(replacement, []byte(`{"type":"user"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, file); err != nil {
		t.Fatal(err)
	}
	second, err := CopyInstanceID(native)
	if err != nil {
		t.Fatal(err)
	}
	if second == first {
		t.Fatalf("replaced native file kept identity %q", first)
	}

	if _, err := CopyInstanceID(sessions.Session{Derived: true}); err == nil {
		t.Fatal("derived session without a key accepted")
	}
}
