export type Agent = string;

/** Supported Agent descriptor returned by /api/status. */
export type AgentInfo = {
  name: string;
  display: string;
  /** Whether the Hub accepts this Agent in a cross-Agent handoff. */
  handoff?: boolean;
};

/** Fallback Agent names; used when backend Agent descriptors are absent. */
export const agentNames: Record<string, string> = {
  codex: "Codex",
  claude: "Claude Code",
};

/**
 * Resolve an Agent display label. The UI keeps its own wording for the Agents
 * it already names ("Claude Code"); any other Agent uses the backend label.
 */
export function agentName(
  agent: string,
  agents?: readonly AgentInfo[],
): string {
  if (agentNames[agent]) return agentNames[agent];
  const matched = agents?.find((item) => item.name === agent);
  return matched?.display || agent;
}

/** Build Agent select options from backend metadata, or fallback order when absent. */
export function resolveAgentOptions(
  agents: readonly AgentInfo[] | undefined,
  fallbackOrder: readonly string[] = ["codex", "claude"],
): AgentInfo[] {
  if (agents && agents.length > 0) {
    return agents.map((item) => ({ name: item.name, display: agentName(item.name, agents) }));
  }
  return fallbackOrder.map((name) => ({
    name,
    display: agentNames[name] ?? name,
  }));
}

/**
 * Target Agent options for one source. A handoff must change Agent, so any
 * listed Agent other than the source is offered; falls back to the legacy
 * pair when backend descriptors are absent.
 */
export function targetAgentOptions(
  sourceAgent?: string,
  agents?: readonly AgentInfo[],
): Agent[] {
  const source = (sourceAgent ?? "").toLowerCase();
  if (agents && agents.length > 0) {
    return agents
      .filter((item) => item.handoff !== false)
      .map((item) => item.name)
      .filter((name) => name.toLowerCase() !== source);
  }
  if (source === "claude") return ["codex"];
  if (source === "codex") return ["claude"];
  return ["codex", "claude"];
}
