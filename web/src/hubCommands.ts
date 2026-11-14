import { api } from "./api";

// HubSessionCommand is the typed wire contract for
// POST /hub/sessions/{id}/commands. Components assemble one of these instead
// of open-coding the endpoint and payload.
export type HubSessionCommand = {
  action: string;
  deviceId: string;
  requestId: string;
  recoveryConfirmed?: boolean;
  workspacePath?: string;
  createWorkspace?: boolean;
  workspaceMode?: "bound" | "default" | "worktree" | "existing";
  workspaceId?: string;
  checkpointId?: string;
  runId?: string;
  branchId?: string;
  sourceRunId?: string;
  [key: string]: unknown;
};

export async function sendHubSessionCommand(
  sessionId: string,
  command: HubSessionCommand,
): Promise<{ id?: string }> {
  return api<{ id?: string }>(
    `/hub/sessions/${encodeURIComponent(sessionId)}/commands`,
    "POST",
    command,
  );
}
