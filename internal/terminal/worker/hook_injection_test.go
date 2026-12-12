package worker

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	terminal "agentrepo/internal/terminal"
)

// The fake Agent here is a Node script, not the test binary: the injected
// --settings flag would be rejected by Go's own flag parser, and only a script
// can prove the real argv and environment reach the child unchanged.
const hookAgentScript = `
const args = process.argv.slice(2);
const index = args.indexOf("--settings");
console.log(index >= 0 ? "SETTINGS-PRESENT" : "SETTINGS-MISSING");
console.log("PATH-NOTE:" + (process.env.AGENTREPO_PATH_NOTE || "none"));
let names = [];
if (index >= 0) {
  const settings = JSON.parse(args[index + 1]);
  names = Object.keys(settings.hooks || {}).sort();
  console.log("HOOKS:" + names.join(","));
}
const post = (payload) => fetch("http://" + process.env.AGENTREPO_HOOK_ADDR + "/hook", {
  method: "POST",
  headers: {
    Authorization: "Bearer " + process.env.AGENTREPO_HOOK_TOKEN,
    "Content-Type": "application/json",
  },
  body: JSON.stringify(payload),
});
Promise.resolve()
  .then(() => post({ event: "session_start", sessionId: "js-native", transcriptPath: "C:/t/js.jsonl" }))
  .then(() => post({ event: "tool_start", toolName: "Bash" }))
  .then(() => console.log("HOOKS-POSTED"))
  .then(() => setTimeout(() => process.exit(0), 3000))
  .catch((cause) => { console.log("HOOKS-FAILED:" + cause); process.exit(0); });
`

func TestClaudeLaunchReceivesProcessScopedHooks(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node is required for the scripted fake Agent")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-claude.js")
	if err := os.WriteFile(script, []byte(hookAgentScript), 0o600); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	note := "源工作目录：/src\n当前工作目录：/dst"
	if err := os.WriteFile(filepath.Join(home, terminal.PathNoteFileName), []byte(note), 0o600); err != nil {
		t.Fatal(err)
	}
	specPath := writeLaunchSpec(t, dir, terminal.Spec{
		Key:        strings.Repeat("d4", 16),
		Agent:      "claude",
		CWD:        dir,
		Home:       home,
		Executable: script,
	})
	_, out, done := startWorkerForTest(t, specPath)
	waitForOutput(t, out, "SETTINGS-PRESENT")
	waitForOutput(t, out, "PATH-NOTE:源工作目录：/src")
	waitForOutput(t, out, "HOOKS:Notification,PostToolUse,PreToolUse,SessionStart,Stop,UserPromptSubmit")
	waitForOutput(t, out, "HOOKS-POSTED")
	// The reporter must reach the worker, which persists both the identity and
	// the activity the Agent reported.
	waitForCondition(t, "hook activity was not persisted", func() bool {
		state, ok := readLaunchState(t, specPath)
		return ok && state.Activity == "running_tool" && state.NativeSessionID == "js-native"
	})
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("fake Agent never exited")
	}
}
