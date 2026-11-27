import { useCallback, useSyncExternalStore } from "react";
import type { PromptAttachment } from "./hubAttachments";

/**
 * Session-scoped composer draft store.
 *
 * HubConversation is unmounted when the workspace switches to 终端/历史, so a
 * component-local draft would be lost with the composer. The store is
 * deliberately module-level and in-memory: it holds the unsent text, the
 * selected image drafts (with their preview URLs and upload state) and the last
 * compose error per session id. It never touches the network or localStorage.
 *
 * The store must be the single owner of these values while a composer is
 * mounted; HubComposer reads it through `useHubDrafts` and mutates it only via
 * the exported helpers so a re-mount restores the exact same draft.
 */
export type HubDraftAttachment = {
  id: string;
  file: File;
  /** Object URL owned by the store; revoked only when the draft is discarded. */
  preview: string;
  status: "uploading" | "ready" | "error";
  uploaded?: PromptAttachment;
  error?: string;
};

export type HubDraftState = {
  text: string;
  drafts: HubDraftAttachment[];
  error: string;
};

const EMPTY: HubDraftState = Object.freeze({
  text: "",
  drafts: [] as HubDraftAttachment[],
  error: "",
});

const states = new Map<string, HubDraftState>();
const listeners = new Map<string, Set<() => void>>();

function notify(sessionId: string): void {
  const set = listeners.get(sessionId);
  if (!set) return;
  for (const listener of set) listener();
}

function update(
  sessionId: string,
  change: (state: HubDraftState) => HubDraftState,
): void {
  const previous = states.get(sessionId) ?? EMPTY;
  const next = change(previous);
  if (next === previous) return;
  states.set(sessionId, next);
  notify(sessionId);
}

export function subscribeHubDrafts(
  sessionId: string,
  listener: () => void,
): () => void {
  let set = listeners.get(sessionId);
  if (!set) {
    set = new Set();
    listeners.set(sessionId, set);
  }
  set.add(listener);
  return () => {
    set!.delete(listener);
    if (set!.size === 0) listeners.delete(sessionId);
  };
}

export function getHubDraftState(sessionId: string): HubDraftState {
  return states.get(sessionId) ?? EMPTY;
}

/** React binding: re-renders the composer when any field of this session changes. */
export function useHubDrafts(sessionId: string): HubDraftState {
  const subscribe = useCallback(
    (listener: () => void) => subscribeHubDrafts(sessionId, listener),
    [sessionId],
  );
  const snapshot = useCallback(
    () => getHubDraftState(sessionId),
    [sessionId],
  );
  return useSyncExternalStore(subscribe, snapshot, snapshot);
}

export function setHubDraftText(sessionId: string, text: string): void {
  update(sessionId, (state) => (state.text === text ? state : { ...state, text }));
}

export function setHubDraftError(sessionId: string, error: string): void {
  update(sessionId, (state) =>
    state.error === error ? state : { ...state, error },
  );
}

export function addHubDrafts(
  sessionId: string,
  drafts: HubDraftAttachment[],
): void {
  if (drafts.length === 0) return;
  update(sessionId, (state) => ({
    ...state,
    drafts: [...state.drafts, ...drafts],
  }));
}

export function patchHubDraftAttachment(
  sessionId: string,
  id: string,
  patch: Partial<HubDraftAttachment>,
): void {
  update(sessionId, (state) => {
    let changed = false;
    const drafts = state.drafts.map((draft) => {
      if (draft.id !== id) return draft;
      changed = true;
      return { ...draft, ...patch };
    });
    return changed ? { ...state, drafts } : state;
  });
}

export function removeHubDraftAttachment(
  sessionId: string,
  id: string,
): HubDraftAttachment | undefined {
  const current = getHubDraftState(sessionId);
  const draft = current.drafts.find((item) => item.id === id);
  update(sessionId, (state) => {
    const drafts = state.drafts.filter((item) => item.id !== id);
    return drafts.length === state.drafts.length ? state : { ...state, drafts };
  });
  return draft;
}

/** Drop every image draft (after a successful send). Previews are not revoked here. */
export function clearHubDraftAttachments(sessionId: string): HubDraftAttachment[] {
  const drafts = getHubDraftState(sessionId).drafts;
  update(sessionId, (state) =>
    state.drafts.length === 0 ? state : { ...state, drafts: [] },
  );
  return drafts;
}
