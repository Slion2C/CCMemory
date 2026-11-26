import assert from "node:assert/strict";
import test from "node:test";
import {
  canAutoConfirmRecovery,
  isSameDeviceReplacement,
  previousRunDevice,
} from "./recoveryPolicy.ts";
import type { View } from "./hubWorkspaceModel.ts";

const view = (options: {
  leaseDevice?: string;
  currentRun?: string;
  runDevice?: string;
}): Pick<View, "state"> =>
  ({
    state: {
      lineageId: "hub-one",
      currentRun: options.currentRun ?? "",
      runs: options.runDevice
        ? {
            "run-1": {
              id: "run-1",
              state: "stopped",
              runtime: {
                deviceId: options.runDevice,
                runtimeId: "rt",
                generation: 1,
              },
              copyId: "copy",
            },
          }
        : {},
      historyHead: { historyOffset: 0, recordCount: 0, chainHash: "" },
      lease: options.leaseDevice
        ? {
            leaseId: "lease",
            copyId: "copy",
            mode: "observed",
            epoch: 1,
            runtime: {
              deviceId: options.leaseDevice,
              runtimeId: "rt",
              generation: 1,
            },
            expiresAt: "2099-01-01T00:00:00Z",
          }
        : undefined,
    },
  }) as Pick<View, "state">;

test("previousRunDevice prefers the active lease then the current run", () => {
  assert.equal(
    previousRunDevice(
      view({ leaseDevice: "dev-a", currentRun: "run-1", runDevice: "dev-b" }),
    ),
    "dev-a",
  );
  assert.equal(
    previousRunDevice(view({ currentRun: "run-1", runDevice: "dev-b" })),
    "dev-b",
  );
  assert.equal(previousRunDevice(view({})), "");
  assert.equal(previousRunDevice(undefined), "");
});

test("same-device recovery auto-confirms, cross-device stays manual", () => {
  const session = view({ currentRun: "run-1", runDevice: "dev-a" });
  assert.equal(canAutoConfirmRecovery(session, "dev-a"), true);
  assert.equal(canAutoConfirmRecovery(session, "dev-b"), false);
  assert.equal(canAutoConfirmRecovery(session, ""), false);
  assert.equal(canAutoConfirmRecovery(view({}), "dev-a"), false);
});

test("runtime replacement is automatic only within one device", () => {
  assert.equal(
    isSameDeviceReplacement({
      oldRuntime: { deviceId: "dev-a" },
      newRuntime: { deviceId: "dev-a" },
    }),
    true,
  );
  assert.equal(
    isSameDeviceReplacement({
      oldRuntime: { deviceId: "dev-a" },
      newRuntime: { deviceId: "dev-b" },
    }),
    false,
  );
});
