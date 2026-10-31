import { useEffect, useRef, useState } from "react";
import { api, type Launch, type LaunchStatus, type Status } from "./api";

/**
 * Shared launch presentation and polling. Both the session card and the
 * new-session dialog read the worker-owned status through this module, so the
 * labels and the poll cadence cannot drift again (they previously disagreed on
 * `unknown` and polled at two different intervals).
 */
export const LAUNCH_POLL_MS = 2000;

export const launchStatusLabels: Record<LaunchStatus, string> = {
  opening: "正在打开原生终端…",
  running: "原生终端运行中",
  exited: "原生终端已退出",
  failed: "原生终端启动失败",
  unknown: "原生终端状态未知，请确认原窗口是否已关闭",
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
 * useStatusLaunches keeps the newest launch registry view alive for surfaces
 * that do not belong to one catalog session, such as a new-session launch whose
 * transcript has not landed yet.
 */
export function useStatusLaunches(): Launch[] {
  const [launches, setLaunches] = useState<Launch[]>([]);
  useEffect(() => {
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
  }, []);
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
