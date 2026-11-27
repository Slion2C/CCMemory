import type { AccessTokenMetadata, DeviceInfo } from "./api";

export type DeviceStatusKind = "online" | "offline" | "revoked";
export type DeviceFilter = "all" | DeviceStatusKind;
export type TokenFilter = "all" | "active" | "revoked" | "expired";

export type ScopeBadge = {
  label: string;
  title: string;
  isAll: boolean;
};

const DEVICE_STATUS_RANK: Record<DeviceStatusKind, number> = {
  online: 0,
  offline: 1,
  revoked: 2,
};

const timeFormatter = new Intl.DateTimeFormat("zh-CN", {
  year: "numeric",
  month: "2-digit",
  day: "2-digit",
  hour: "2-digit",
  minute: "2-digit",
  hour12: false,
});

/** Classify one Runner device into its operator-facing availability bucket. */
export function deviceStatusKind(
  device: Pick<DeviceInfo, "status" | "online">,
): DeviceStatusKind {
  if (device.status === "revoked") return "revoked";
  return device.online ? "online" : "offline";
}

/** Order devices by availability (online -> offline -> revoked), then most
 * recently seen, then display name. */
export function sortDevices<T extends DeviceInfo>(devices: T[]): T[] {
  return [...devices].sort((a, b) => {
    const rank =
      DEVICE_STATUS_RANK[deviceStatusKind(a)] -
      DEVICE_STATUS_RANK[deviceStatusKind(b)];
    if (rank) return rank;
    const seenA = Date.parse(a.lastSeenAt ?? "");
    const seenB = Date.parse(b.lastSeenAt ?? "");
    const hasA = Number.isFinite(seenA);
    const hasB = Number.isFinite(seenB);
    if (hasA !== hasB) return hasB ? 1 : -1;
    if (hasA && hasB && seenA !== seenB) return seenB - seenA;
    return (a.name || a.id).localeCompare(b.name || b.id, "zh-Hans-CN");
  });
}

export function countDevices(devices: DeviceInfo[]): {
  all: number;
  online: number;
  offline: number;
  revoked: number;
} {
  let online = 0;
  let offline = 0;
  let revoked = 0;
  for (const device of devices) {
    const kind = deviceStatusKind(device);
    if (kind === "online") online += 1;
    else if (kind === "offline") offline += 1;
    else revoked += 1;
  }
  return { all: devices.length, online, offline, revoked };
}

export function filterDevices(
  devices: DeviceInfo[],
  filter: DeviceFilter,
  query: string,
): DeviceInfo[] {
  const needle = query.trim().toLowerCase();
  return sortDevices(devices).filter((device) => {
    if (filter !== "all" && deviceStatusKind(device) !== filter) return false;
    if (!needle) return true;
    const agents = (device.capabilities?.agents ?? [])
      .map((agent) => `${agent.name} ${agent.version ?? ""}`)
      .join(" ");
    const repos = (device.allowedRepos ?? []).join(" ");
    return `${device.name} ${device.id} ${device.hostname ?? ""} ${device.os ?? ""} ${device.arch ?? ""} ${device.runtimeId ?? ""} ${agents} ${repos}`
      .toLowerCase()
      .includes(needle);
  });
}

export function countTokens(tokens: AccessTokenMetadata[]): {
  all: number;
  active: number;
  revoked: number;
  expired: number;
} {
  let active = 0;
  let revoked = 0;
  let expired = 0;
  for (const token of tokens) {
    if (token.status === "active") active += 1;
    else if (token.status === "revoked") revoked += 1;
    else if (token.status === "expired") expired += 1;
  }
  return { all: tokens.length, active, revoked, expired };
}

export function filterTokens(
  tokens: AccessTokenMetadata[],
  filter: TokenFilter,
  query: string,
): AccessTokenMetadata[] {
  const needle = query.trim().toLowerCase();
  return tokens.filter((token) => {
    if (filter !== "all" && token.status !== filter) return false;
    if (!needle) return true;
    return `${token.label} ${token.id} ${token.allowedRepos.join(" ")}`
      .toLowerCase()
      .includes(needle);
  });
}

/** Format an ISO-8601 timestamp into a compact Chinese display string. */
export function formatAdminTime(iso?: string): string {
  if (!iso || iso.startsWith("0001")) return "—";
  const ms = Date.parse(iso);
  if (!Number.isFinite(ms)) return "—";
  return timeFormatter.format(new Date(ms));
}

/** Format one authorized repoKey into a scannable chip label while keeping the
 * exact server key for tooltips. */
export function formatScopeEntry(repoKey: string): ScopeBadge {
  const key = (repoKey ?? "").trim();
  if (key === "*") {
    return { label: "全部仓库", title: "*", isAll: true };
  }
  if (key.startsWith("git:")) {
    const clean = key.slice(4).replace(/\.git$/i, "");
    const parts = clean.split("/").filter(Boolean);
    const label = parts.length >= 2 ? parts.slice(-2).join("/") : clean || key;
    return { label, title: key, isAll: false };
  }
  if (key.startsWith("local:hub:")) {
    return { label: "Hub 临时会话", title: key, isAll: false };
  }
  if (key.startsWith("local:")) {
    const tail = key.split(":").filter(Boolean).at(-1) ?? "";
    return {
      label: tail ? `本机 · ${tail.slice(0, 8)}` : "本机目录",
      title: key,
      isAll: false,
    };
  }
  return { label: key || "未指定", title: key, isAll: false };
}

function sanitizeCommandArg(value: string): string {
  return value.replace(/[\r\n\0]+/g, " ").trim();
}

function quoteIfNeeded(value: string): string {
  if (/^[A-Za-z0-9._:/-]+$/.test(value)) return value;
  return `"${value.replace(/([\\"`$])/g, "\\$1")}"`;
}

/** Build a reference Runner pairing command without duplicating the raw secret
 * outside the dedicated one-time reveal code box. */
export function buildRunnerPairCommand(
  origin: string,
  deviceName?: string,
): string {
  const cleanOrigin =
    sanitizeCommandArg(origin).replace(/\/+$/, "") || "http://127.0.0.1:7434";
  const parts = [
    "agentrepo",
    "runner",
    "--hub-url",
    quoteIfNeeded(cleanOrigin),
    "--pair-token",
    "<配对码>",
  ];
  const cleanName = sanitizeCommandArg(deviceName ?? "");
  if (cleanName) {
    parts.push("--device-name", quoteIfNeeded(cleanName));
  }
  return parts.join(" ");
}
