package tailnet

import (
	"context"
	"path/filepath"
	"testing"
)

func TestStateDirIsInsideTheDataDirectory(t *testing.T) {
	dir := StateDir(filepath.Join("base", "data"))
	if dir != filepath.Join("base", "data", "tailnet") {
		t.Fatalf("StateDir = %q", dir)
	}
}

func TestOpenRequiresAPrivateStateDirectory(t *testing.T) {
	// The check runs before any node, socket or state file exists, so it is safe
	// on a machine without tailnet access.
	if _, err := Open(context.Background(), Options{}); err == nil {
		t.Fatal("an empty state directory must be rejected before any node starts")
	}
	if _, err := Open(context.Background(), Options{Dir: "   "}); err == nil {
		t.Fatal("a blank state directory must be rejected")
	}
}

func TestNodeWithoutDomainCannotServeHTTPS(t *testing.T) {
	node := &Node{}
	if node.Domain() != "" {
		t.Fatal("a node without a certificate domain must report an empty domain")
	}
	if _, err := node.ListenTLS(); err != ErrNoDomain {
		t.Fatalf("ListenTLS error = %v, want ErrNoDomain", err)
	}
}
