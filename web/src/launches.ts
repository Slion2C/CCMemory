import { useEffect, useRef, useState } from "react";
import { api, type Launch, type LaunchStatus, type Session, type Status } from "./api";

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
export function pickLaunch(launches: Launch[], key: string): Launch | undefined {
  const matches = launches.filter((launch) => launch.key === key);
  const active = matches.filter(isActiveLaunch);
  return (active.length > 0 ? active : matches).at(-1);
}

/** New-session launches are keyed new-<agent>-<hash> until a transcript exists. */
export function isNewSessionKey(key: string): boolean {
  return key.startsWith("new-");
}

/** Windows native paths are case-insensitive and may carry a trailing slash. */
function sameCwd(a: string, b: string): boolean {
  const normalize = (value: string) =>
    value.replace(/[\\/]+$/, "").replace(/\//g, "\\").toLowerCase();
  return normalize(a) === normalize(b);
}

/**
 * pickSessionLaunch resolves the launch a catalog row should show. A live
 * launch for the session key wins; a launch created through /api/new matches by
 * Agent + working directory until its first transcript turns the row into a
 * catalog session, and also while its worker is in unknown state.
 */
export function pickSessionLaunch(
  launches: Launch[],
  session: Pick<Session, "key" | "agent" | "cwd">,
): Launch | undefined {
  const direct = launches.filter((launch) => launch.key === session.key);
  const activeDirect = direct.filter(isActiveLaunch).at(-1);
  if (activeDirect) return activeDirect;

  const fresh = launches
    .filter(
      (launch) =>
        isNewSessionKey(launch.key) &&
        launch.agent === session.agent &&
        sameCwd(launch.cwd, session.cwd) &&
        (isActiveLaunch(launch) || launch.status === "unknown"),
    )
    .at(-1);
  if (fresh) return fresh;

  return direct.at(-1);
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
  return api<Launch>(`/sessions/${encodeURIComponent(key)}/open`, "POST", {});
}

/** Clear an unknown launch after the user confirms the original process is gone. */
export async function acknowledgeLaunch(launchId: string): Promise<void> {
  await api(`/launches/${encodeURIComponent(launchId)}/acknowledge`, "POST", {
    confirmed: true,
  });
}

/**
 * useLaunchPoll follows one known launch until it reaches a terminal state.
 * The callback ref keeps the interval stable across renders; the worker's
 * status file stays the single source of truth.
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
    let cancelled = false;
    const poll = async () => {
      try {
        const result = await api<Status>("/status");
        if (cancelled) return;
        const current = result.launches.find((item) => item.id === launchId);
        if (current) update.current(current);
      } catch {
        // Keep the last known status; the next tick may recover.
      }
    };
    const timer = window.setInterval(() => void poll(), LAUNCH_POLL_MS);
    return () => {
      cancelled = true;
      window.clearInterval(timer);
    };
  }, [active, launchId]);
}

/**
 * useStatusLaunches keeps the newest launch registry view alive for every
 * surface: session cards resolve their launch by key, the panel also matches
 * new-session launches by Agent + cwd, and bare launches poll by ID.
 */
export function useStatusLaunches(enabled = true): Launch[] {
  const [launches, setLaunches] = useState<Launch[]>([]);
  useEffect(() => {
    if (!enabled) {
      // A signed-out identity must not keep the previous launch paths on screen.
      setLaunches([]);
      return;
    }
    let cancelled = false;
    const poll = async () => {
      try {
        const result = await api<Status>("/status");
        if (!cancelled) setLaunches(result.launches);
      } catch {
        // The next tick may recover; keep the last known list.
      }
    };
    void poll();
    const timer = window.setInterval(() => void poll(), LAUNCH_POLL_MS);
    return () => {
      cancelled = true;
      window.clearInterval(timer);
    };
  }, [enabled]);
  return launches;
}

/** Fetch the authoritative record for one launch, or undefined when absent. */
export async function fetchLaunch(launchId: string): Promise<Launch | undefined> {
  try {
    const result = await api<Status>("/status");
    return result.launches.find((item) => item.id === launchId);
  } catch {
    return undefined;
  }
}
