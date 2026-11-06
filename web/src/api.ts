import {
  isAbortError,
  sessionCurrent,
  sessionEpoch,
  sessionSignal,
} from "./authView";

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
	deviceId?: string;
	deviceName?: string;
	repoKey?: string;
	repoName?: string;
	localOnly?: boolean;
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

export type RepoWorkspace = {
  deviceId: string;
  deviceName: string;
  online: boolean;
  cwd: string;
  project: string;
  repoKey: string;
  repoName: string;
  localOnly: boolean;
  worktreeRoot: string;
  commonDir: string;
  remoteUrl: string;
  headSha: string;
  clean: boolean;
  statusKnown: boolean;
  isGit: boolean;
  updatedAt: string;
};

export type RepositorySummary = {
  repoKey: string;
  name: string;
  localOnly: boolean;
  sessionCount: number;
  workspaces: RepoWorkspace[];
};

export type Message = { role: "user" | "assistant" | "tool"; text: string; time?: string };

/** One decoded message inside a history-only projection record. */
export type LiveMessage = {
  role: string;
  kind?: string;
  text: string;
  timestamp?: string;
  lineOffset?: number;
  lineEndOffset?: number;
  msgIndex?: number;
};

/**
 * One projected native record. `omitted` records keep their position and hash
 * but carry no text, so a single oversized line never blocks the cursor.
 */
export type LiveProjectionRecord = {
  recordId: string;
  offset: number;
  endOffset: number;
  rawHash: string;
  omitted?: boolean;
  messages: LiveMessage[];
};

/** One accepted live item. Only `projection` items carry readable text. */
export type LiveItem = {
  seq: number;
  kind: string;
  copyId: string;
  batchId: string;
  authority?: string;
  projection?: LiveProjectionRecord;
  generation: number;
  manifestSha256: string;
};

/** One page of one live kind. `authority` is never canonical. */
export type LivePage = {
  kind: string;
  authority: string;
  items: LiveItem[];
  next: number;
  hasMore: boolean;
};

/** Bounded projection-only search hits, never canonical or restorable. */
export type LiveSearch = {
  query: string;
  authority: "history-only";
  hits: LiveItem[];
};

export type WarningDetail = { kind: string; message: string };

export type History = {
  messages: Message[];
  before: number;
  hasMore: boolean;
  warnings: string[];
  warningDetails?: WarningDetail[];
  syncState?: SyncState;
  syncBoundary?: SyncState;
};

export type SyncState = {
  deviceId: string;
  deviceName?: string;
  deviceOnline: boolean;
  committedOffset: number;
  syncedRecords: number;
  syncedAt?: string;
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

export { isAbortError };

let onUnauthorized: (() => void) | null = null;

/** App registers this so a 401 clears the previous identity before the next paint. */
export function setUnauthorizedHandler(handler: (() => void) | null): void {
  onUnauthorized = handler;
}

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
  const epoch = sessionEpoch();
  let response: Response;
  try {
    response = await fetch("/api" + path, {
      method,
      signal: sessionSignal(),
      headers: method === "GET" || method === "HEAD" ? {} : { "Content-Type": "application/json" },
      body: method === "GET" || method === "HEAD" ? undefined : JSON.stringify(body ?? {}),
    });
  } catch (cause) {
    if (isAbortError(cause) || !sessionCurrent(epoch)) {
      throw new ApiError("请求已取消", 0);
    }
    throw cause;
  }
  if (!sessionCurrent(epoch)) {
    throw new ApiError("请求已取消", 0);
  }
  if (!response.ok) {
    const value = (await response.json().catch(() => ({ error: `HTTP ${response.status}` }))) as ErrorBody;
    if (
      response.status === 401 &&
      path !== "/auth/login" &&
      sessionCurrent(epoch)
    ) {
      onUnauthorized?.();
    }
    throw new ApiError(value.error ?? `HTTP ${response.status}`, response.status, value.launchId, value.status);
  }
  return response.json() as Promise<T>;
}

/**
 * liveItems pages one live kind of one lineage. The projection kind is
 * history-only text; its `after` cursor is the last item seq the caller saw.
 */
export function liveItems(
  lineageId: string,
  kind: "projection" | "delta",
  after: number,
  limit = 128,
): Promise<LivePage> {
  const query = `after=${after}&limit=${limit}`;
  return api<LivePage>(
    `/hub/protocol/lineages/${encodeURIComponent(lineageId)}/live/${kind}?${query}`,
  );
}

/** Search only stored history-only projection text, with a bounded hit limit. */
export function liveSearch(
  lineageId: string,
  query: string,
  limit = 32,
): Promise<LiveSearch> {
  const params = new URLSearchParams({ q: query, limit: String(limit) });
  return api<LiveSearch>(
    `/hub/protocol/lineages/${encodeURIComponent(lineageId)}/live/search?${params}`,
  );
}
