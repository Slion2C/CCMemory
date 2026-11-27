package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agentrepo/internal/sessions"
	"agentrepo/internal/sessions/lineage"
	"agentrepo/internal/storage/contentfs"
)

// storeCASObject writes one object into the Hub content store layout.
func storeCASObject(t *testing.T, dataDir string, payload []byte) string {
	t.Helper()
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	dir := filepath.Join(contentfs.ObjectsDir(dataDir), digest[:2])
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, digest), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	return digest
}

// TestVerifyWorkspaceSupplementsAcceptsAStoredObject proves the Hub verifier
// rehashes the declared asset instead of trusting the declaration.
func TestVerifyWorkspaceSupplementsAcceptsAStoredObject(t *testing.T) {
	dataDir := t.TempDir()
	payload := []byte("a Hub-stored dataset")
	digest := storeCASObject(t, dataDir, payload)
	items := []sessions.WorkspaceSupplement{{Path: "data/sample.bin", SHA256: digest, Size: int64(len(payload))}}
	if err := verifyWorkspaceSupplements(context.Background(), dataDir, items); err != nil {
		t.Fatalf("verify: %v", err)
	}
}

// TestVerifyWorkspaceSupplementsRefusesInvalidDeclarations covers every refusal
// the Hub must apply to untrusted bytes.
func TestVerifyWorkspaceSupplementsRefusesInvalidDeclarations(t *testing.T) {
	dataDir := t.TempDir()
	payload := []byte("payload")
	digest := storeCASObject(t, dataDir, payload)
	size := int64(len(payload))
	ctx := context.Background()

	cases := map[string]struct {
		items []sessions.WorkspaceSupplement
		want  error
	}{
		"size mismatch": {
			items: []sessions.WorkspaceSupplement{{Path: "data/a.bin", SHA256: digest, Size: size + 1}},
			want:  lineage.ErrConflict,
		},
		"duplicate path": {
			items: []sessions.WorkspaceSupplement{
				{Path: "data/a.bin", SHA256: digest, Size: size},
				{Path: "data/a.bin", SHA256: digest, Size: size},
			},
			want: lineage.ErrConflict,
		},
		"parent escape": {
			items: []sessions.WorkspaceSupplement{{Path: "../a.bin", SHA256: digest, Size: size}},
			want:  lineage.ErrConflict,
		},
		"absolute path": {
			items: []sessions.WorkspaceSupplement{{Path: "/etc/passwd", SHA256: digest, Size: size}},
			want:  lineage.ErrConflict,
		},
		"credential path": {
			items: []sessions.WorkspaceSupplement{{Path: ".env", SHA256: digest, Size: size}},
			want:  lineage.ErrConflict,
		},
		"cache path": {
			items: []sessions.WorkspaceSupplement{{Path: "node_modules/pkg/a.bin", SHA256: digest, Size: size}},
			want:  lineage.ErrConflict,
		},
		"zero size": {
			items: []sessions.WorkspaceSupplement{{Path: "data/a.bin", SHA256: digest}},
			want:  lineage.ErrConflict,
		},
		"invalid digest": {
			items: []sessions.WorkspaceSupplement{{Path: "data/a.bin", SHA256: "not-a-digest", Size: size}},
			want:  lineage.ErrConflict,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := verifyWorkspaceSupplements(ctx, dataDir, tc.items)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

// TestVerifyWorkspaceSupplementsRequiresTheObject proves a declaration that names
// a missing object cannot become a checkpoint.
func TestVerifyWorkspaceSupplementsRequiresTheObject(t *testing.T) {
	dataDir := t.TempDir()
	items := []sessions.WorkspaceSupplement{{Path: "data/a.bin", SHA256: strings.Repeat("a", 64), Size: 7}}
	if err := verifyWorkspaceSupplements(context.Background(), dataDir, items); err == nil {
		t.Fatal("a missing object was accepted")
	}
}

// TestVerifyWorkspaceSupplementsIgnoresAnEmptyDeclaration keeps every existing
// checkpoint unaffected.
func TestVerifyWorkspaceSupplementsIgnoresAnEmptyDeclaration(t *testing.T) {
	if err := verifyWorkspaceSupplements(context.Background(), t.TempDir(), nil); err != nil {
		t.Fatalf("nil declaration: %v", err)
	}
}
