package httpapi

import (
	"testing"

	"agentrepo/internal/sessions/lineage"
)

// A session object may be downloaded when a checkpoint of that session names it: its manifest,
// one of its objects, or, for a checkpoint with a code binding, the code manifest or bundle.
// Any other digest is refused.
func TestSessionObjectAllowListCoversCodeBinding(t *testing.T) {
	state := lineage.State{Checkpoints: map[string]lineage.Checkpoint{
		"ckpt-code": {
			ID: "ckpt-code", Manifest: "nativemanifest", Objects: []string{"nativeobject"},
			Code: &lineage.CodeBinding{ManifestSHA256: "codemanifest", BundleSHA256: "codebundle"},
		},
		"ckpt-plain": {ID: "ckpt-plain", Manifest: "plainmanifest"},
	}}
	allowed := map[string]bool{
		"nativemanifest": true, "nativeobject": true, "codemanifest": true, "codebundle": true, "plainmanifest": true,
	}
	for sha, want := range allowed {
		if got := sessionObjectAllowed(state, sha); got != want {
			t.Fatalf("sessionObjectAllowed(%q) = %v, want %v", sha, got, want)
		}
	}
	if sessionObjectAllowed(state, "unrelated") {
		t.Fatal("a digest no checkpoint names must be refused")
	}
	plainOnly := lineage.State{Checkpoints: map[string]lineage.Checkpoint{
		"ckpt-plain": {ID: "ckpt-plain", Manifest: "plainmanifest"},
	}}
	if sessionObjectAllowed(plainOnly, "codemanifest") {
		t.Fatal("a code digest of a checkpoint without a binding must be refused")
	}
}
