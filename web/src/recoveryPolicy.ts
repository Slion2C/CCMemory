import type { View } from "./hubWorkspaceModel.ts";

/** The device that currently owns (or last owned) the session run. */
export function previousRunDevice(
  view: Pick<View, "state"> | undefined,
): string {
  if (!view) return "";
  return (
    view.state.lease?.runtime.deviceId ||
    view.state.runs[view.state.currentRun ?? ""]?.runtime.deviceId ||
    ""
  );
}

export function sameDevice(previous?: string, target?: string): boolean {
  return !!previous && !!target && previous === target;
}

/** A runtime replacement always revokes the old instance on one device; a
 * cross-device pair would be a different operation and stays manual. */
export function isSameDeviceReplacement(request: {
  oldRuntime: { deviceId: string };
  newRuntime: { deviceId: string };
}): boolean {
  return sameDevice(request.oldRuntime.deviceId, request.newRuntime.deviceId);
}

/** Same-device recovery and replacement may proceed automatically: the
 * operator is acting on the machine that owns the old runtime. Cross-device
 * starts keep the explicit risk confirmation. */
export function canAutoConfirmRecovery(
  view: Pick<View, "state"> | undefined,
  target: string,
): boolean {
  return sameDevice(previousRunDevice(view), target);
}
