import { useCallback, useEffect, useRef, useState } from "react";
import { ApiError } from "./api";
import { sessionCurrent, sessionEpoch } from "./authView";

/** Closing a credential dialog aborts transport AND fences late secret replies. */
export function usePrivateRequest() {
  const generation = useRef(0);
  const mounted = useRef(true);
  const pending = useRef<AbortController | undefined>(undefined);
  const cancel = useCallback(() => {
    generation.current += 1;
    pending.current?.abort();
    pending.current = undefined;
  }, []);
  const begin = useCallback(() => {
    cancel();
    const currentGeneration = generation.current;
    const epoch = sessionEpoch();
    const controller = new AbortController();
    pending.current = controller;
    return {
      signal: controller.signal,
      current: () => mounted.current && !controller.signal.aborted &&
        currentGeneration === generation.current && sessionCurrent(epoch),
    };
  }, [cancel]);
  useEffect(() => {
    mounted.current = true;
    return () => { mounted.current = false; cancel(); };
  }, [cancel]);
  return { begin, cancel };
}

export function useRetryCooldown() {
  const [until, setUntil] = useState(0);
  const [now, setNow] = useState(Date.now());
  useEffect(() => {
    if (!until) return;
    const timer = window.setInterval(() => {
      const next = Date.now();
      setNow(next);
      if (next >= until) setUntil(0);
    }, 250);
    return () => window.clearInterval(timer);
  }, [until]);
  const apply = useCallback((cause: unknown) => {
    if (!(cause instanceof ApiError) || cause.status !== 429) return;
    const next = Date.now();
    setNow(next);
    setUntil(next + Math.max(1, Math.min(cause.retryAfter ?? 5, 3600)) * 1000);
  }, []);
  return { remaining: until ? Math.max(0, Math.ceil((until - now) / 1000)) : 0, apply };
}

/** Dialog focus stays inside; Escape uses the same secret-clearing close path. */
export function usePrivateDialog(onClose: () => void) {
  const dialog = useRef<HTMLDivElement>(null);
  const close = useRef(onClose);
  // Remember the opener during render. The effect runs after autoFocus, so
  // reading document.activeElement there would restore a control inside the dialog.
  const previous = useRef<Element | null>(null);
  if (previous.current === null) previous.current = document.activeElement;
  close.current = onClose;
  useEffect(() => {
    const elements = () => Array.from(dialog.current?.querySelectorAll<HTMLElement>(
      'button:not([disabled]), input:not([disabled]), select:not([disabled]), textarea:not([disabled]), a[href], [tabindex="0"]',
    ) ?? []).filter((element) => !element.closest("[hidden]"));
    elements()[0]?.focus();
    const keydown = (event: KeyboardEvent) => {
      if (event.key === "Escape") { event.preventDefault(); close.current(); }
      if (event.key !== "Tab") return;
      const controls = elements();
      if (!controls.length) { event.preventDefault(); dialog.current?.focus(); return; }
      const first = controls[0];
      const last = controls[controls.length - 1];
      if (!dialog.current?.contains(document.activeElement) || (event.shiftKey && document.activeElement === first)) {
        event.preventDefault(); (event.shiftKey ? last : first).focus();
      } else if (!event.shiftKey && document.activeElement === last) { event.preventDefault(); first.focus(); }
    };
    document.addEventListener("keydown", keydown);
    return () => {
      document.removeEventListener("keydown", keydown);
      const opener = previous.current;
      if (opener instanceof HTMLElement && opener.isConnected) opener.focus();
    };
  }, []);
  return dialog;
}
