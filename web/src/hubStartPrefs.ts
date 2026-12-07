/** Last-used launch configuration for one Hub session.
 *
 * The operator's Runner and workspace choice are remembered per lineage. A
 * missing or unreadable record falls back to the existing defaults (the
 * session's recorded directory and the project default), so storage problems
 * never block a start. */
export type HubStartPrefs = {
  target: string;
  workspaceMode: string;
  workspacePath: string;
};

const PREFIX = "agentrepo.hub.start.";

function key(sessionId: string): string {
  return PREFIX + sessionId;
}

export function loadHubStartPrefs(sessionId: string): HubStartPrefs | null {
  if (!sessionId) return null;
  try {
    const raw = window.localStorage.getItem(key(sessionId));
    if (!raw) return null;
    const value = JSON.parse(raw) as Partial<HubStartPrefs> | null;
    if (!value || typeof value !== "object") return null;
    return {
      target: typeof value.target === "string" ? value.target : "",
      workspaceMode:
        typeof value.workspaceMode === "string" ? value.workspaceMode : "default",
      workspacePath:
        typeof value.workspacePath === "string" ? value.workspacePath : "",
    };
  } catch {
    return null;
  }
}

export function saveHubStartPrefs(
  sessionId: string,
  prefs: HubStartPrefs,
): void {
  if (!sessionId) return;
  try {
    window.localStorage.setItem(key(sessionId), JSON.stringify(prefs));
  } catch {
    /* private mode or quota: the in-memory selection still works */
  }
}
