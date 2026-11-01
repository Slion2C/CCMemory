/** View state that must not survive a logout or a 401. */
export type HeldSession<T, L> = {
  sessions: T[];
  selectedKey: string;
  selectedSession?: T;
  panelLaunch?: L;
  appliedQuery: string;
};

/**
 * Drop the previous identity's catalog, selection, launch and search.
 * A later login must not keep showing that session's title, path or native id.
 */
export function afterAuthLoss<T, L>(
  _screen: HeldSession<T, L>,
): HeldSession<T, L> {
  return {
    sessions: [],
    selectedKey: "",
    selectedSession: undefined,
    panelLaunch: undefined,
    appliedQuery: "",
  };
}

/** The panel may show a selected session only while this identity is signed in. */
export function displayedSession<T extends { key: string }>(input: {
  sessionReady: boolean;
  sessions: T[];
  selectedKey: string;
  selectedSession?: T;
}): T | undefined {
  if (!input.sessionReady) return undefined;
  return (
    input.sessions.find((item) => item.key === input.selectedKey) ??
    input.selectedSession
  );
}

/** Aborts in-flight fetches and ignores responses that belong to an older epoch. */
export class RequestGate {
  private epoch = 0;
  private controller = new AbortController();

  current(): number {
    return this.epoch;
  }

  signal(): AbortSignal {
    return this.controller.signal;
  }

  isCurrent(epoch: number): boolean {
    return epoch === this.epoch;
  }

  invalidate(): number {
    this.controller.abort();
    this.controller = new AbortController();
    this.epoch += 1;
    return this.epoch;
  }
}

const requests = new RequestGate();

export function sessionEpoch(): number {
  return requests.current();
}

export function sessionSignal(): AbortSignal {
  return requests.signal();
}

export function sessionCurrent(epoch: number): boolean {
  return requests.isCurrent(epoch);
}

export function invalidateSessionRequests(): number {
  return requests.invalidate();
}

export function isAbortError(cause: unknown): boolean {
  return (
    (typeof DOMException !== "undefined" &&
      cause instanceof DOMException &&
      cause.name === "AbortError") ||
    (cause instanceof Error && cause.name === "AbortError")
  );
}
