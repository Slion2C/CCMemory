package main

import "testing"

// The hook entry point must never fail the Agent and must never write to
// stdout: a Claude hook's stdout is merged into model context.
func TestHookEntryIsSilentWithoutCallback(t *testing.T) {
	t.Setenv("AGENTREPO_HOOK_ADDR", "")
	t.Setenv("AGENTREPO_HOOK_TOKEN", "")
	if code := runApplication([]string{"__hook", "claude"}); code != 0 {
		t.Fatalf("__hook exit code = %d", code)
	}
}
