export type Agent = "codex" | "claude";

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

export type History = {
  messages: Message[];
  before: number;
  hasMore: boolean;
  warnings: string[];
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

export type RefreshResult = { warnings: string[] };

export type Status = {
  roots: { agent: Agent; home: string }[];
  launches: Launch[];
  time: string;
  terminalScope: string;
};

export async function api<T>(path: string, method = "GET", body?: unknown): Promise<T> {
  const r = await fetch("/api" + path, {
    method,
    headers: method === "GET" || method === "HEAD" ? {} : { "Content-Type": "application/json" },
    body: method === "GET" || method === "HEAD" ? undefined : JSON.stringify(body ?? {}),
  });
  if (!r.ok) {
    const value = await r.json().catch(() => ({ error: `HTTP ${r.status}` }));
    throw new Error(value.error ?? `HTTP ${r.status}`);
  }
  return r.json() as Promise<T>;
}
