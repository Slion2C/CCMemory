import { useEffect } from "react";

export type Resource =
  | "directory" | "devices" | "executions" | "history" | "launches" | "live" | "all";
export function notifyResource(resource: Resource) {
  window.dispatchEvent(
    new CustomEvent("agentrepo-change", { detail: resource }),
  );
}

// Invalidation bursts share one refresh; an event during a request schedules
// one follow-up. Hidden pages do no background reads, and late replies cannot
// update a component whose identity/effect has changed.
export function useLiveRefresh(
  refresh: (isCurrent: () => boolean) => Promise<unknown> | void,
  resources: string,
  enabled = true,
  interval = 60000,
) {
  useEffect(() => {
    if (!enabled) return;
    let disposed = false;
    let running = false;
    let dirty = false;
    let timer: number | undefined;
    let fallback: number | undefined;
    const isCurrent = () => !disposed;
    const schedule = () => {
      dirty = true;
      if (disposed || document.hidden || running || timer !== undefined) return;
      timer = window.setTimeout(() => {
        timer = undefined;
        void run();
      }, 150);
    };
    const run = async () => {
      if (disposed || document.hidden || running) return;
      running = true;
      dirty = false;
      try {
        await refresh(isCurrent);
      } catch {
        /* caller owns error presentation */
      } finally {
        running = false;
        if (dirty && !disposed) schedule();
      }
    };
    const changed = (event: Event) => {
      const resource = (event as CustomEvent<Resource>).detail;
      if (resource === "all" || resources.split(" ").includes(resource))
        schedule();
    };
    const visible = () => {
      if (timer !== undefined) {
        window.clearTimeout(timer);
        timer = undefined;
      }
      if (fallback !== undefined) {
        window.clearInterval(fallback);
        fallback = undefined;
      }
      if (!document.hidden) {
        schedule();
        fallback = window.setInterval(schedule, interval);
      }
    };
    window.addEventListener("agentrepo-change", changed);
    window.addEventListener("focus", schedule);
    document.addEventListener("visibilitychange", visible);
    // First paint should never wait for the notification debounce window.
    if (!document.hidden) {
      void run();
      fallback = window.setInterval(schedule, interval);
    }
    return () => {
      disposed = true;
      window.clearTimeout(timer);
      window.clearInterval(fallback);
      window.removeEventListener("agentrepo-change", changed);
      window.removeEventListener("focus", schedule);
      document.removeEventListener("visibilitychange", visible);
    };
  }, [refresh, resources, enabled, interval]);
}
