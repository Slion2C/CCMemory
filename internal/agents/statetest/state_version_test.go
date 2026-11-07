package statetest

import (
	"testing"

	"agentrepo/internal/agents/claude"

	agentstate "agentrepo/internal/agentstate"
)

func TestParseVersion(t *testing.T) {
	cases := []struct {
		raw  string
		want agentstate.Version
		ok   bool
	}{
		{"2.1.316 (Claude Code)", agentstate.Version{Major: 2, Minor: 1, Patch: 316}, true},
		{"claude 2.1.296", agentstate.Version{Major: 2, Minor: 1, Patch: 296}, true},
		{"2.2.0", agentstate.Version{Major: 2, Minor: 2, Patch: 0}, true},
		{"no version", agentstate.Version{}, false},
		{"2.1", agentstate.Version{}, false},
		{"1.2.3.4", agentstate.Version{Major: 1, Minor: 2, Patch: 3}, true},
		{"build 2024.11.1", agentstate.Version{Major: 2024, Minor: 11, Patch: 1}, true},
		{"2..1", agentstate.Version{}, false},
	}
	for _, tc := range cases {
		got, ok := agentstate.ParseVersion(tc.raw)
		if ok != tc.ok || got != tc.want {
			t.Errorf("ParseVersion(%q) = %+v, %v; want %+v, %v", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}

func TestVersionCompareAndSupportedRange(t *testing.T) {
	if (agentstate.Version{Major: 2, Minor: 1, Patch: 295}).Compare(agentstate.Version{Major: 2, Minor: 1, Patch: 296}) >= 0 {
		t.Fatal("2.1.295 must sort before 2.1.296")
	}
	if (agentstate.Version{Major: 2, Minor: 2, Patch: 0}).Compare(agentstate.Version{Major: 2, Minor: 1, Patch: 999}) <= 0 {
		t.Fatal("minor version must dominate patch")
	}
	if agentstate.VersionInRange(claude.State{}, agentstate.Version{Major: 2, Minor: 1, Patch: 295}) {
		t.Fatal("2.1.295 is below the locked range")
	}
	if !agentstate.VersionInRange(claude.State{}, agentstate.Version{Major: 2, Minor: 1, Patch: 296}) || !agentstate.VersionInRange(claude.State{}, agentstate.Version{Major: 2, Minor: 1, Patch: 316}) {
		t.Fatal("lower bound and verified build must be supported")
	}
	if agentstate.VersionInRange(claude.State{}, agentstate.Version{Major: 2, Minor: 2, Patch: 0}) || agentstate.VersionInRange(claude.State{}, agentstate.Version{Major: 3, Minor: 0, Patch: 0}) {
		t.Fatal("2.2.0 is an exclusive upper bound")
	}
	verified := agentstate.Version{Major: 2, Minor: 1, Patch: 316}
	if verified.String() != "2.1.316" {
		t.Fatalf("String = %q", verified.String())
	}
}
