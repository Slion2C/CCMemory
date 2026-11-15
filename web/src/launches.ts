import { notifyResource, useLiveRefresh } from "./liveRefresh";
import { useCallback, useEffect, useRef, useState } from "react";
import {
  api,
  type AgentInfo,
  type Launch,
  type LaunchStatus,
  type Session,
  type Status,
} from "./api";

let cachedAgents: AgentInfo[] = [];

function publishAgents(agents?: AgentInfo[]) {
  if (!agents || agents.length === 0) return;
  cachedAgents = agents;
  window.dispatchEvent(new CustomEvent("agentrepo-agents", { detail: agents }));
}

/**
 * Shared launch presentation, resolution and actions. The session card, the
 * right-hand panel and the new-session dialog all read the worker-owned status
 * through this module, so the labels and the poll cadence cannot drift again.
 */
export const LAUNCH_POLL_MS = 2000;

export const launchStatusLabels: Record<LaunchStatus, string> = {
  opening: "正在启动终端…",
  running: "终端运行中",
  exited: "终端已退出",
  failed: "终端启动失败",
  unknown: "终端状态未知，请确认原终端进程是否已退出",
};

/** opening/running launches are the ones that can be observed live. */
export function isActiveLaunch(launch: Launch): boolean {
  return launch.status === "opening" || launch.status === "running";
}

/**
 * pickLaunch prefers a live launch for one session key, then the newest record.
 * The status list is ordered oldest first, so the last match is newest.
 */
export function pickLaunch(
  launches: Launch[],
  key: string,
): Launch | undefined {
  const matches = launches.filter((launch) => launch.key === key);
  const active = matches.filter(isActiveLaunch);
  return (active.length > 0 ? active : matches).at(-1);
}

/** New-session launches are keyed new-<agent>-<hash> until a transcript exists. */
export function isNewSessionKey(key: string): boolean {
  return key.startsWith("new-");
}

/** Resolve only an exact session key. A shared cwd is never a session identity. */
export function pickSessionLaunch(
  launches: Launch[],
  session: Pick<Session, "key" | "agent" | "cwd">,
): Launch | undefined {
  const direct = launches.filter((launch) => launch.key === session.key && launch.agent === session.agent);
  return direct.filter(isActiveLaunch).at(-1) ?? direct.at(-1);
}

/**
 * mergeLaunch lets a locally known record (an open response, a 409 adopt, an
 * acknowledge) win over the polled registry until the registry catches up. An
 * active record always wins over an inactive one so a newer launch in another
 * tab is not hidden by a stale local exit.
 */
export function mergeLaunch(
  local: Launch | undefined,
  discovered: Launch | undefined,
): Launch | undefined {
  if (!local) return discovered;
  if (!discovered) return local;
  if (discovered.id === local.id) return discovered;
  return isActiveLaunch(discovered) || !isActiveLaunch(local)
    ? discovered
    : local;
}

/** Resume one catalog session in the embedded terminal. */
export async function openSession(key: string): Promise<Launch> {
  const launch = await api<Launch>(
    `/sessions/${encodeURIComponent(key)}/open`,
    "POST",
    {},
  );
  notifyResource("launches");
  return launch;
}

/** Clear an unknown launch after the user confirms the original process is gone. */
export async function acknowledgeLaunch(launchId: string): Promise<void> {
  await api(`/launches/${encodeURIComponent(launchId)}/acknowledge`, "POST", {
    confirmed: true,
  });
}

/**
 * Subscribe to the App-owned status registry for one launch. Dialogs never
 * create another status polling loop; the worker remains the source of truth.
 */
export function useLaunchPoll(
  launchId: string,
  active: boolean,
  onUpdate: (launch: Launch) => void,
) {
  const update = useRef(onUpdate);
  update.current = onUpdate;
  useEffect(() => {
    if (!active || !launchId) return;
    const changed = (event: Event) => {
      const launch = (event as CustomEvent<Launch[]>).detail.find(
        (item) => item.id === launchId,
      );
      if (launch) update.current(launch);
    };
    window.addEventListener("agentrepo-launch-status", changed);
    notifyResource("launches");
    return () => window.removeEventListener("agentrepo-launch-status", changed);
  }, [active, launchId]);
}

/**
 * useStatusLaunches keeps the newest launch registry view alive for every
 * surface: session cards resolve their launch by key, the panel also matches
 * new-session launches by Agent + cwd, and dialogs share the same snapshot.
 * Active local processes use a short interval; idle registries back off.
 */
export function useStatusLaunches(enabled = true): Launch[] {
  const [launches, setLaunches] = useState<Launch[]>([]);
  useEffect(() => {
    if (!enabled) setLaunches([]);
  }, [enabled]);
  const refresh = useCallback(async (isCurrent: () => boolean) => {
    try {
      const result = await api<Status>("/status");
      if (!isCurrent()) return;
      publishAgents(result.agents);
      setLaunches(result.launches);
      window.dispatchEvent(
        new CustomEvent("agentrepo-launch-status", { detail: result.launches }),
      );
    } catch {
      /* reconnect/fallback can recover */
    }
  }, []);
  useLiveRefresh(
    refresh,
    "launches",
    enabled,
    launches.some(isActiveLaunch) ? LAUNCH_POLL_MS : 30000,
  );
  return launches;
}

/**
 * Return catalogue Agents populated by /api/status, optionally fetching /status
 * once when no status loop has populated the cache yet (e.g. in Hub mode).
 */
export function useAgents(fetchIfEmpty = false): AgentInfo[] {
  const [agents, setAgents] = useState<AgentInfo[]>(() => cachedAgents);
  useEffect(() => {
    const onAgents = (event: Event) => {
      setAgents((event as CustomEvent<AgentInfo[]>).detail);
    };
    window.addEventListener("agentrepo-agents", onAgents);
    if (cachedAgents.length > 0) {
      setAgents(cachedAgents);
    } else if (fetchIfEmpty) {
      let cancelled = false;
      void api<Status>("/status")
        .then((result) => {
          if (cancelled || !result.agents || result.agents.length === 0) return;
          publishAgents(result.agents);
        })
        .catch(() => {
          /* fallback options handle absent backend list */
        });
      return () => {
        cancelled = true;
        window.removeEventListener("agentrepo-agents", onAgents);
      };
    }
    return () => window.removeEventListener("agentrepo-agents", onAgents);
  }, [fetchIfEmpty]);
  return agents;
}

/** Fetch the authoritative record for one launch, or undefined when absent. */
export async function fetchLaunch(
  launchId: string,
): Promise<Launch | undefined> {
  try {
    const result = await api<Status>("/status");
    return result.launches.find((item) => item.id === launchId);
  } catch {
    return undefined;
  }
}
