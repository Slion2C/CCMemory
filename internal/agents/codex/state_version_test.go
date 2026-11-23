package codex

import "testing"

func TestAcceptWriterVersionRequiresExactKnownBuild(t *testing.T) {
	state := State{}
	if _, ok := state.ParseVersion("0.169.0"); !ok {
		t.Fatal("0.169.0 must parse as a writer version")
	}
	if !state.AcceptWriterVersion("0.169.0") {
		t.Fatal("the verified 0.169.0 build must be accepted")
	}
	for _, unknown := range []string{"0.169.1", "0.170.0-alpha.1", "0.167.0-alpha.4.1"} {
		if state.AcceptWriterVersion(unknown) {
			t.Fatalf("%s is not an explicitly verified writer build", unknown)
		}
	}
}
