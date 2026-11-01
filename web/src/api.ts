export type Agent = "codex" | "claude";

/** User-facing Agent names; the single copy used by every view. */
export const agentNames: Record<Agent, string> = {
  codex: "Codex",
  claude: "Claude Code",
};

/** Resolve an Agent string that may come from launch records or the API. */
export function agentName(agent: string): string {
  return agentNames[agent as Agent] ?? agent;
}

export type Session = {
  key: string;
  id: string;
  agent: Agent;
  title: string;
  cwd: string;
  project: string;
  updated: string;
  size: number;
  favorite: boolean;
  hidden: boolean;
};

export type Message = { role: "user" | "assistant" | "tool"; text: string; time?: string };

export type WarningDetail = { kind: string; message: string };

export type History = {
  messages: Message[];
  before: number;
  hasMore: boolean;
  warnings: string[];
  warningDetails?: WarningDetail[];
};

export type LaunchStatus = "opening" | "running" | "exited" | "failed" | "unknown";

export type Launch = {
  id: string;
  key: string;
  agent: string;
  cwd: string;
  status: LaunchStatus;
  error?: string;
  created: string;
};

export type RefreshResult = {
  warnings: string[];
  warningDetails?: WarningDetail[];
};

export type Status = {
  roots: { agent: Agent; home: string }[];
  launches: Launch[];
  time: string;
  terminalScope: string;
};

export type AuthStatus = {
  mode: "local" | "hub";
  authenticated: boolean;
  admin: boolean;
  allowedRepos: string[];
};

export type AgentCapability = {
  name: string;
  path?: string;
  version?: string;
  available: boolean;
};

export type DeviceInfo = {
  id: string;
  name: string;
  status: string;
  runtimeId?: string;
  os?: string;
  arch?: string;
  hostname?: string;
  capabilities: { agents: AgentCapability[] };
  online: boolean;
  lastSeenAt?: string;
};

export type PairingCode = {
  token: string;
  deviceName: string;
  allowedRepos: string[];
  expiresAt: string;
};

/** ApiError exposes the HTTP status so callers can react to 409 (stale cursor)
 * differently from a generic failure. A blocked open also carries the existing
 * launch, so the UI can offer "查看实时终端" instead of restarting it. */
export class ApiError extends Error {
  readonly status: number;
  readonly launchId?: string;
  readonly launchStatus?: string;

  constructor(message: string, status: number, launchId?: string, launchStatus?: string) {
    super(message);
    this.name = "ApiError";
    this.status = status;
    this.launchId = launchId;
    this.launchStatus = launchStatus;
  }
}

type ErrorBody = { error?: string; launchId?: string; status?: string };

export async function api<T>(path: string, method = "GET", body?: unknown): Promise<T> {
  const r = await fetch("/api" + path, {
    method,
    headers: method === "GET" || method === "HEAD" ? {} : { "Content-Type": "application/json" },
    body: method === "GET" || method === "HEAD" ? undefined : JSON.stringify(body ?? {}),
  });
  if (!r.ok) {
    const value = (await r.json().catch(() => ({ error: `HTTP ${r.status}` }))) as ErrorBody;
    throw new ApiError(value.error ?? `HTTP ${r.status}`, r.status, value.launchId, value.status);
  }
  return r.json() as Promise<T>;
}
