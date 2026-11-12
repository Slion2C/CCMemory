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

export type Message = {
  /** Client-side source identity, independent of message text. */
  viewKey?: string;
  role: "user" | "assistant" | "tool" | "system";
  text: string;
  time?: string;
  /** Structured GUI metadata decoded from the native record. */
  meta?: StructuredMeta;
};

/** Kinds the backend assigns to one block of a conversation. */
export type BlockKind =
  | "text"
  | "tool_call"
  | "tool_result"
  | "plan"
  | "question"
  | "approval_request"
  | "system_notice";

export type DiffFileSummary = {
  path: string;
  additions?: number;
  deletions?: number;
  preview?: string;
};

export type PlanStep = { step: string; status: string };

export type QuestionItem = { header?: string; prompt: string; options?: string[] };

/**
 * StructuredMeta is the GUI view of one decoded block: correlation id, tool
 * name, bounded summary, diff preview and omitted-body flag. It is optional so
 * a plain text message stays exactly what it was.
 */
export type StructuredMeta = {
  kind: BlockKind;
  callId?: string;
  toolName?: string;
  summary?: string;
  isError?: boolean;
  bodyOmitted?: boolean;
  files?: DiffFileSummary[];
  plan?: PlanStep[];
  questions?: QuestionItem[];
};

/** One message inside a live transcript stream frame. */
export type StreamMessage = {
  role: string;
  kind?: string;
  text: string;
  timestamp?: string;
  meta?: StructuredMeta;
  lineOffset?: number;
  lineEndOffset?: number;
  msgIndex?: number;
};

/** One server-sent frame of GET /api/sessions/{key}/stream. */
export type StreamFrame = {
  messages: StreamMessage[];
  startOffset?: number;
  nextOffset: number;
  fileHeadHash?: string;
  hasOlder?: boolean;
  turnState?: string;
  reason?: string;
};

/** Turn activity derived from the transcript when no hook reported one. */
export type TurnState =
  | "idle"
  | "thinking"
  | "running_tool"
  | "awaiting_approval"
  | "awaiting_input";

/** One decoded message inside a history-only projection record. */
export type LiveMessage = {
  role: string;
  kind?: string;
  text: string;
  timestamp?: string;
  meta?: StructuredMeta;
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
  /** Agent-native session id once a transcript is bound to this launch. */
  nativeSessionId?: string;
  /** Derived turn activity of the bound transcript. */
  activity?: TurnState;
  activityUpdatedAt?: string;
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

/** Cross-agent handoff stages. The UI only needs to know which stages are
 * active and which still allow cancellation. */
export type HandoffStatus =
  | "requested"
  | "preflighting"
  | "stopping"
  | "summarizing"
  | "summary_ready"
  | "target_creating"
  | "ready"
  | "failed"
  | "cancelled";

export type Handoff = {
  id: string;
  requestId?: string;
  status: HandoffStatus;
  failureCode?: string;
  failureMessage?: string;
  attempt: number;
  sourceLineageId: string;
  sourceAgent: string;
  sourceDeviceId: string;
  sourceCwd?: string;
  sourceRepoKey?: string;
  sourceCommit?: string;
  sourceTreeSha?: string;
  sourcePreflight?: "passed" | "failed";
  sourcePreflightMessage?: string;
  targetPreflight?: "passed" | "failed";
  targetPreflightMessage?: string;
  targetAgent: string;
  targetDeviceId: string;
  targetCwd: string;
  targetLineageId?: string;
  targetCopyId?: string;
  targetNativeKey?: string;
  targetThreadId?: string;
  targetNativePath?: string;
  /** What the target device proved when target_create_failed occurred. */
  targetCreateProof?: "not_started" | "thread_exists" | "unknown";
  summarySha256?: string;
  summaryBytes?: number;
  summaryTokensEstimated?: number;
  skillVersion?: string;
  redactionRuleVersion?: string;
  redactionCount?: number;
  /** Derived by the server from handoff.Status; the panel never re-declares
   * the status sets. */
  active: boolean;
  cancellable: boolean;
  /** Retry action from handoff.RetryPlan, or the reason it is blocked. */
  retryLabel?: string;
  retryBlocked?: string;
  targetTurnStatus?: string;
  targetRecovered?: boolean;
  hubRedactionRuleVersion?: string;
  hubRedactionCount?: number;
  createdAt: string;
  updatedAt: string;
  readyAt?: string;
};

/** Stored summary metadata and body returned by the administrator preview. */
export type HandoffSummary = {
  summary: {
    sha256: string;
    bytes: number;
    tokensEstimated: number;
    skillVersion: string;
    redactionRuleVersion: string;
    redactionCount: number;
  };
  body: string;
};

export type HandoffCreate = {
  sourceLineageId: string;
  targetDeviceId: string;
  targetCwd: string;
  targetAgent: string;
  requestId?: string;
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

export type AccessTokenMetadata = {
  id: string;
  label: string;
  allowedRepos: string[];
  createdAt: string;
  expiresAt: string;
  revokedAt?: string;
  status: "active" | "revoked" | "expired";
};
export type AccessTokenPage = { tokens: AccessTokenMetadata[]; nextCursor?: string };
export type CreatedAccessToken = AccessTokenMetadata & { token: string };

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
  readonly retryAfter?: number;

  constructor(message: string, status: number, launchId?: string, launchStatus?: string, retryAfter?: number) {
    super(message);
    this.name = "ApiError";
    this.status = status;
    this.launchId = launchId;
    this.launchStatus = launchStatus;
    this.retryAfter = retryAfter;
  }
}

type ErrorBody = { error?: string; launchId?: string; status?: string };

/** Only delta-seconds Retry-After is accepted; dates/overflow are not trusted. */
export function retryAfterSeconds(value: string | null): number | undefined {
  if (!value || !/^[0-9]{1,10}$/.test(value)) return undefined;
  const seconds = Number(value);
  return Number.isFinite(seconds) ? Math.max(1, Math.min(seconds, 3600)) : undefined;
}

export function securityError(cause: unknown, fallback: string): string {
  if (cause instanceof ApiError && cause.status === 429) {
    return cause.retryAfter ? `操作过于频繁，请等待 ${cause.retryAfter} 秒后重试。` : "操作过于频繁，请稍后重试。";
  }
  if (cause instanceof ApiError && cause.status === 403) return "没有执行此操作的权限。";
  if (cause instanceof ApiError && cause.status === 400) return "请求无效，请检查名称和仓库授权范围。";
  return fallback;
}

export async function api<T>(path: string, method = "GET", body?: unknown, options: { signal?: AbortSignal } = {}): Promise<T> {
  const epoch = sessionEpoch();
  const controller = new AbortController();
  const signals = [sessionSignal(), options.signal].filter((signal): signal is AbortSignal => Boolean(signal));
  const abort = () => controller.abort();
  signals.forEach((signal) => {
    if (signal.aborted) abort();
    else signal.addEventListener("abort", abort, { once: true });
  });
  try {
    const response = await fetch("/api" + path, {
      method,
      signal: controller.signal,
      headers: method === "GET" || method === "HEAD" ? {} : { "Content-Type": "application/json" },
      body: method === "GET" || method === "HEAD" ? undefined : JSON.stringify(body ?? {}),
    });
    if (!sessionCurrent(epoch) || controller.signal.aborted) throw new ApiError("请求已取消", 0);
    if (!response.ok) {
      if (response.status === 401 && path !== "/auth/login") onUnauthorized?.();
      const value = (await response.json().catch(() => ({}))) as ErrorBody;
      // Credential endpoints never reflect server-provided text (which may echo input).
      const sensitive = path.startsWith("/auth/") || path.includes("/pairing-tokens");
      const message = response.status === 429 ? "操作过于频繁，请稍后重试。"
        : sensitive ? (response.status === 401 ? "登录失败，请检查登录方式与凭据。" : "凭据管理操作失败。")
        : value.error ?? `HTTP ${response.status}`;
      throw new ApiError(message, response.status, value.launchId, value.status,
        response.status === 429 ? retryAfterSeconds(response.headers.get("Retry-After")) : undefined);
    }
    const value = await response.json() as T;
    if (!sessionCurrent(epoch) || controller.signal.aborted) throw new ApiError("请求已取消", 0);
    return value;
  } catch (cause) {
    // The 401 handler invalidates the epoch itself; retain its HTTP status while
    // component generation guards prevent old-identity state from repainting.
    if (cause instanceof ApiError && cause.status === 401) throw cause;
    if (isAbortError(cause) || controller.signal.aborted || !sessionCurrent(epoch)) throw new ApiError("请求已取消", 0);
    throw cause;
  } finally {
    signals.forEach((signal) => signal.removeEventListener("abort", abort));
  }
}

/** One Hub handoff, read by ID. */
export function fetchHandoff(id: string): Promise<Handoff> {
  return api<Handoff>(`/hub/handoffs/${encodeURIComponent(id)}`);
}

/** Every handoff for a source lineage, newest first. */
export function listHandoffs(sourceLineageId: string): Promise<Handoff[]> {
  return api<Handoff[]>(
    `/hub/handoffs?sourceLineageId=${encodeURIComponent(sourceLineageId)}`,
  );
}

/** Administrator create. A repeated requestId resolves to the same record. */
export function createHandoff(input: HandoffCreate): Promise<Handoff> {
  return api<Handoff>("/hub/handoffs", "POST", input);
}

/** Cancel through summary_ready. target_creating and later return 409. */
export function cancelHandoff(id: string): Promise<Handoff> {
  return api<Handoff>(`/hub/handoffs/${encodeURIComponent(id)}`, "POST", {
    action: "cancel",
  });
}

/** Read the stored summary body and metadata. Administrator only in this slice. */
export function fetchHandoffSummary(id: string): Promise<HandoffSummary> {
  return api<HandoffSummary>(
    `/hub/handoffs/${encodeURIComponent(id)}/summary`,
  );
}

/** Re-run the summary at the same source cut after summary_ready. */
/** Confirm the summary and create the target lineage. Idempotent. */
export function confirmHandoff(id: string): Promise<Handoff> {
  return api<Handoff>(`/hub/handoffs/${encodeURIComponent(id)}`, "POST", {
    action: "confirm",
  });
}

/** Retry a failed handoff at the stage its failure code allows. */
export function retryHandoff(id: string): Promise<Handoff> {
  return api<Handoff>(`/hub/handoffs/${encodeURIComponent(id)}`, "POST", {
    action: "retry",
  });
}

export function regenerateHandoff(id: string): Promise<Handoff> {
  return api<Handoff>(`/hub/handoffs/${encodeURIComponent(id)}`, "POST", {
    action: "regenerate",
  });
}

let streamAuthProbe: { epoch: number; promise: Promise<boolean> } | undefined;
/** SSE/WS do not expose HTTP 401 to JS. Probe before retrying a failed stream. */
export function checkStreamAuthentication(): Promise<boolean> {
  const epoch = sessionEpoch();
  if (streamAuthProbe?.epoch === epoch) return streamAuthProbe.promise;
  const promise: Promise<boolean> = api<AuthStatus>("/auth/status").then((status) => {
    if (!sessionCurrent(epoch)) return false;
    if (status.mode === "hub" && !status.authenticated) {
      onUnauthorized?.();
      return false;
    }
    return true;
  }).catch((cause) => {
    if (cause instanceof ApiError && (cause.status === 0 || cause.status === 401)) return false;
    throw cause;
  }).finally(() => {
    if (streamAuthProbe?.promise === promise) streamAuthProbe = undefined;
  });
  streamAuthProbe = { epoch, promise };
  return promise;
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
  signal?: AbortSignal,
): Promise<LivePage> {
  const query = `after=${after}&limit=${limit}`;
  return api<LivePage>(
    `/hub/protocol/lineages/${encodeURIComponent(lineageId)}/live/${kind}?${query}`,
    "GET", undefined, { signal },
  );
}

/**
 * One conversation window read from the newest projection record. Items stay in
 * native order; `oldestSeq` pages older history and `newestSeq` drives the
 * incremental cursor, so history paging cannot block new replies.
 */
export type ConversationPage = {
  kind: string;
  authority: "history-only";
  items: LiveItem[];
  oldestSeq: number;
  newestSeq: number;
  hasEarlier: boolean;
};

/**
 * conversationItems reads projection windows from the tail. Omitting `before`
 * opens on the newest records instead of walking the whole projection history.
 */
export function conversationItems(
  lineageId: string,
  before = 0,
  limit = 128,
  signal?: AbortSignal,
): Promise<ConversationPage> {
  const params = new URLSearchParams({ limit: String(limit) });
  if (before > 0) params.set("before", String(before));
  return api<ConversationPage>(
    `/hub/protocol/lineages/${encodeURIComponent(lineageId)}/conversation?${params}`,
    "GET", undefined, { signal },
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

/** The same-origin SSE endpoint of one native transcript. */
export function sessionStreamUrl(key: string): string {
  return `/api/sessions/${encodeURIComponent(key)}/stream`;
}

export type TerminalInputKind = "prompt" | "interrupt";

export type TerminalInput = {
  /** Client idempotency key; a retry with the same id is a no-op. */
  id: string;
  kind: TerminalInputKind;
  text?: string;
  inputHolder?: string;
  sessionKey?: string;
  expectedHeadHash?: string;
};

export type TerminalInputResult = { status: string; id: string; kind: string };

/**
 * sendTerminalInput writes one GUI prompt or interrupt into the launch's PTY.
 * The server validates the launch state and encodes the keystrokes; the browser
 * never talks to the worker directly.
 */
export function sendTerminalInput(
  launchId: string,
  input: TerminalInput,
  signal?: AbortSignal,
): Promise<TerminalInputResult> {
  return api<TerminalInputResult>(
    `/launches/${encodeURIComponent(launchId)}/input`,
    "POST",
    input,
    { signal },
  );
}
