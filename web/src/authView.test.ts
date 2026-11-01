import assert from "node:assert/strict";
import { test } from "node:test";
import { afterAuthLoss, displayedSession, RequestGate } from "./authView.ts";

const secret = {
  key: "codex:native-1",
  title: "未授权会话",
  cwd: "D:/secret",
  id: "native-1",
};

test("logout and 401 drop the previous session", () => {
  const held = {
    sessions: [secret],
    selectedKey: secret.key,
    selectedSession: secret,
    panelLaunch: { id: "launch-1" },
    appliedQuery: "未授权",
  };
  const cleared = afterAuthLoss(held);
  assert.deepEqual(cleared.sessions, []);
  assert.equal(cleared.selectedKey, "");
  assert.equal(cleared.selectedSession, undefined);
  assert.equal(cleared.panelLaunch, undefined);
  assert.equal(cleared.appliedQuery, "");
  assert.equal(
    displayedSession({
      sessionReady: false,
      sessions: cleared.sessions,
      selectedKey: cleared.selectedKey,
      selectedSession: cleared.selectedSession,
    }),
    undefined,
  );
  assert.equal(
    displayedSession({
      sessionReady: true,
      sessions: [],
      selectedKey: secret.key,
      selectedSession: secret,
    })?.title,
    secret.title,
  );
});

test("invalidate aborts in-flight requests and ignores their epoch", () => {
  const gate = new RequestGate();
  const signal = gate.signal();
  const epoch = gate.current();
  const next = gate.invalidate();
  assert.equal(signal.aborted, true);
  assert.notEqual(next, epoch);
  assert.equal(gate.isCurrent(epoch), false);
  assert.equal(gate.signal().aborted, false);
  assert.equal(gate.isCurrent(next), true);
});
