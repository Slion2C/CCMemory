package codecheckpoint

import (
	"errors"
	"testing"
)

func TestValidateRelPath(t *testing.T) {
	bad := []string{
		"", "/abs/file", "C:/x", "../escape", "a/../b", "a//b", "./x", "a/./b",
		".git", ".git/config", "sub/.GIT/hooks/x", "Sub/.Git",
		`back\slash`, "nul\x00byte",
	}
	for _, p := range bad {
		if err := validateRelPath(p); !errors.Is(err, ErrUnsafePath) {
			t.Errorf("validateRelPath(%q) = %v, want ErrUnsafePath", p, err)
		}
	}
	good := []string{"a.txt", "dir/sub/file.go", ".gitignore", ".github/workflows/ci.yml", "x.git.txt"}
	for _, p := range good {
		if err := validateRelPath(p); err != nil {
			t.Errorf("validateRelPath(%q) = %v, want nil", p, err)
		}
	}
}

func TestExclusionReason(t *testing.T) {
	cases := map[string]string{
		".env":                  ReasonSensitiveEnv,
		".env.production":       ReasonSensitiveEnv,
		"config/.env.local":     ReasonSensitiveEnv,
		"certs/server.pem":      ReasonSensitiveCredential,
		"keys/deploy.KEY":       ReasonSensitiveCredential,
		"id_ed25519":            ReasonSensitiveCredential,
		".npmrc":                ReasonSensitiveCredential,
		".agentrepo/state.json": ReasonAgentrepoState,
		"app/.agentrepo/x":      ReasonAgentrepoState,
		"node_modules/a/b.js":   ReasonCache,
		"pkg/__pycache__/m.pyc": ReasonCache,
		".DS_Store":             ReasonCache,
		"src/main.go":           "",
		"docs/environment.md":   "",
		"keys.txt":              "",
	}
	for p, want := range cases {
		if got := exclusionReason(p, nil); got != want {
			t.Errorf("exclusionReason(%q) = %q, want %q", p, got, want)
		}
	}
	extra := []string{"build/", "*.tmp"}
	if got := exclusionReason("build/out.o", extra); got != ReasonUserPattern {
		t.Errorf("directory pattern: got %q", got)
	}
	if got := exclusionReason("deep/x/file.tmp", extra); got != ReasonUserPattern {
		t.Errorf("basename pattern: got %q", got)
	}
}

func TestRefNameStaysInNamespace(t *testing.T) {
	if got := refNameFor("", "cp1"); got != RefPrefix+"cp1" {
		t.Fatalf("ref = %s", got)
	}
	if got := refNameFor("sess", "cp1"); got != RefPrefix+"sess/cp1" {
		t.Fatalf("ref = %s", got)
	}
	if err := validateIdentifier("checkpoint id", "heads/main"); err == nil {
		t.Fatal("slash accepted in checkpoint id")
	}
}
