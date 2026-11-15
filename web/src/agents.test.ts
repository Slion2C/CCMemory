import assert from "node:assert/strict";
import { test } from "node:test";
import {
  agentName,
  resolveAgentOptions,
  targetAgentOptions,
  type AgentInfo,
} from "./agentCatalog.ts";

const backendAgents: AgentInfo[] = [
  { name: "claude", display: "Claude", handoff: true },
  { name: "codex", display: "Codex", handoff: true },
  { name: "opencode", display: "OpenCode", handoff: true },
];

test("agentName keeps the UI wording for known Agents and uses backend labels for others", () => {
  assert.equal(agentName("claude"), "Claude Code");
  assert.equal(agentName("codex"), "Codex");
  assert.equal(agentName("claude", backendAgents), "Claude Code");
  assert.equal(agentName("opencode", backendAgents), "OpenCode");
  assert.equal(agentName("unknown", backendAgents), "unknown");
});

test("resolveAgentOptions uses backend list when present and falls back otherwise", () => {
  assert.deepEqual(resolveAgentOptions(undefined), [
    { name: "codex", display: "Codex" },
    { name: "claude", display: "Claude Code" },
  ]);
  assert.deepEqual(resolveAgentOptions([], ["claude", "codex"]), [
    { name: "claude", display: "Claude Code" },
    { name: "codex", display: "Codex" },
  ]);
  assert.deepEqual(resolveAgentOptions(backendAgents), [
    { name: "claude", display: "Claude Code" },
    { name: "codex", display: "Codex" },
    { name: "opencode", display: "OpenCode" },
  ]);
});

test("targetAgentOptions returns every listed agent except source and falls back cleanly", () => {
  assert.deepEqual(targetAgentOptions("claude"), ["codex"]);
  assert.deepEqual(targetAgentOptions("codex"), ["claude"]);
  assert.deepEqual(targetAgentOptions(undefined), ["codex", "claude"]);

  assert.deepEqual(targetAgentOptions("claude", backendAgents), [
    "codex",
    "opencode",
  ]);
  assert.deepEqual(targetAgentOptions("OPENCODE", backendAgents), [
    "claude",
    "codex",
  ]);

  const withoutHandoff: AgentInfo[] = [
    { name: "claude", display: "Claude", handoff: true },
    { name: "codex", display: "Codex", handoff: true },
    { name: "opencode", display: "OpenCode", handoff: false },
  ];
  assert.deepEqual(targetAgentOptions("claude", withoutHandoff), ["codex"]);
});
