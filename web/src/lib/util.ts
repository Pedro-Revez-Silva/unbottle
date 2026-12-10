import { useQueryClient } from "@tanstack/react-query";
import { useCallback, useEffect, useLayoutEffect, useRef, useState, type RefObject } from "react";
import { endView, recheck } from "./identity";
import { applyLiveEvent, type LiveEvent } from "./live";

// One EventSource for the app; server events refresh exactly the queries they affect (live.ts).
// Reconnects with bounded exponential backoff if a proxy/deploy closes the stream, checks
// session validity on error, and catches up stale queries after a reconnect.
export function useLiveUpdates() {
  const qc = useQueryClient();
  useEffect(() => {
    let closed = false;
    let es: EventSource | null = null;
    let timer: ReturnType<typeof setTimeout> | null = null;
    let backoffMs = 1000;
    let connectedOnce = false;

    const connect = () => {
      if (closed) return;
      const src = new EventSource("/api/events");
      es = src;
      src.onopen = () => {
        backoffMs = 1000;
        if (connectedOnce) void qc.invalidateQueries();
        connectedOnce = true;
      };
      // The server ends the stream with this event when the session or membership behind it
      // no longer holds: nothing shown from the old identity may stay on screen.
      src.addEventListener("signed-out", () => {
        closed = true;
        src.close();
        endView(qc);
      });
      src.onmessage = (e) => {
        try {
          void applyLiveEvent(qc, JSON.parse(e.data) as LiveEvent);
        } catch {
          // Ignore malformed keepalive/event payloads.
        }
      };
      src.onerror = () => {
        if (closed) return;
        void recheck();
        if (src.readyState === EventSource.CLOSED) {
          src.close();
          const wait = backoffMs;
          backoffMs = Math.min(backoffMs * 2, 30_000);
          timer = setTimeout(connect, wait);
        }
      };
    };

    connect();
    return () => {
      closed = true;
      if (timer != null) clearTimeout(timer);
      es?.close();
    };
  }, [qc]);
}

// Guards dynamic external hrefs against non-http(s) schemes (e.g. javascript:).
export function safeHref(url?: string): string | undefined {
  if (!url) return undefined;
  try {
    const u = new URL(url, window.location.origin);
    if (u.protocol === "http:" || u.protocol === "https:") return u.href;
  } catch {
    // Reject malformed URLs.
  }
  return undefined;
}

export function short(sha?: string) {
  return sha ? sha.slice(0, 7) : "";
}

export function sectionLabel(title: string, ordinal: number): string {
  const numbered = /^\s*(?:step\s+)?(\d+)\s*[.):–—-]\s+/i.exec(title);
  if (!numbered || Number(numbered[1]) !== ordinal) return title;
  return title.slice(numbered[0].length).trim() || title;
}

export function ago(iso: string) {
  const s = (Date.now() - new Date(iso).getTime()) / 1000;
  if (s < 60) return "just now";
  if (s < 3600) return `${Math.floor(s / 60)}m ago`;
  if (s < 86400) return `${Math.floor(s / 3600)}h ago`;
  return `${Math.floor(s / 86400)}d ago`;
}

export function clock(sec: number) {
  const t = Math.max(0, Math.floor(sec));
  return `${Math.floor(t / 60)}:${String(t % 60).padStart(2, "0")}`;
}

export function bytes(n: number) {
  if (n < 1024) return `${n} B`;
  if (n < 1024 ** 2) return `${(n / 1024).toFixed(0)} KB`;
  if (n < 1024 ** 3) return `${(n / 1024 ** 2).toFixed(1)} MB`;
  return `${(n / 1024 ** 3).toFixed(2)} GB`;
}

export function useKey(handler: (e: KeyboardEvent) => void, deps: unknown[]) {
  useEffect(() => {
    const fn = (e: KeyboardEvent) => {
      const t = e.target as HTMLElement;
      if (t.isContentEditable || ["INPUT", "TEXTAREA", "SELECT"].includes(t.tagName)) return;
      if (e.metaKey || e.ctrlKey || e.altKey) return;
      handler(e);
    };
    window.addEventListener("keydown", fn);
    return () => window.removeEventListener("keydown", fn);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, deps);
}

// A stable function that always calls the latest render's handler, so memoized children
// can take callbacks without re-rendering whenever the parent does.
export function useEvent<A extends unknown[], R>(fn: (...args: A) => R): (...args: A) => R {
  const ref = useRef(fn);
  ref.current = fn;
  return useCallback((...args: A) => ref.current(...args), []);
}

// A boolean preference kept in localStorage.
export function useStoredFlag(key: string, initial: boolean): [boolean, (v: boolean) => void] {
  const [v, setV] = useState(() => {
    try {
      const s = localStorage.getItem(key);
      return s === null ? initial : s === "1";
    } catch {
      return initial;
    }
  });
  const set = useCallback(
    (next: boolean) => {
      setV(next);
      try {
        localStorage.setItem(key, next ? "1" : "0");
      } catch {
        // Private mode or storage disabled: keep the in-memory value.
      }
    },
    [key],
  );
  return [v, set];
}

export function useMediaQuery(query: string) {
  const [match, setMatch] = useState(() => window.matchMedia(query).matches);
  useEffect(() => {
    const m = window.matchMedia(query);
    const on = () => setMatch(m.matches);
    on();
    m.addEventListener("change", on);
    return () => m.removeEventListener("change", on);
  }, [query]);
  return match;
}

// Minimal readable label for each path in a list: bare basename when unique, or the
// shortest trailing path segments needed to tell duplicate basenames apart.
export function disambiguatePaths(paths: string[]): Map<string, string> {
  const unique = [...new Set(paths)];
  const parts = new Map(unique.map((p) => [p, p.split("/")]));
  const depth = new Map(unique.map((p) => [p, 1]));
  const label = (p: string, d: number) => parts.get(p)!.slice(-d).join("/");
  for (;;) {
    const counts = new Map<string, string[]>();
    for (const p of unique) {
      const l = label(p, depth.get(p)!);
      const group = counts.get(l);
      if (group) group.push(p);
      else counts.set(l, [p]);
    }
    let grew = false;
    for (const group of counts.values()) {
      if (group.length < 2) continue;
      for (const p of group) {
        const cur = depth.get(p)!;
        if (cur < parts.get(p)!.length) {
          depth.set(p, cur + 1);
          grew = true;
        }
      }
    }
    if (!grew) break;
  }
  return new Map(unique.map((p) => [p, label(p, depth.get(p)!)]));
}

// Shifts an absolutely positioned popover left until it fits on screen, again on resize
// and rotation. Phone and foldable browsers zoom the whole page out when something sticks
// out past the right edge, which also pushes the popover's own buttons out of reach.
export function useKeepOnScreen(ref: RefObject<HTMLElement | null>, open = true) {
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    const fit = () => {
      el.style.translate = "";
      const r = el.getBoundingClientRect();
      const over = r.right - (document.documentElement.clientWidth - 8);
      if (over > 0) el.style.translate = `${-Math.min(over, Math.max(0, r.left - 8))}px 0`;
    };
    fit();
    window.addEventListener("resize", fit);
    return () => window.removeEventListener("resize", fit);
  }, [ref, open]);
}

// Moves keyboard focus into a dialog popover when it opens, without fighting an explicit
// autoFocus control already focused inside it.
export function useFocusDialog(ref: RefObject<HTMLElement | null>, open = true) {
  useEffect(() => {
    if (!open) return;
    const el = ref.current;
    if (!el || el.contains(document.activeElement)) return;
    const first = el.querySelector<HTMLElement>('button:not([disabled]), [href], input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])');
    (first ?? el).focus();
  }, [ref, open]);
}

export function useTitle(title: string | undefined) {
  useEffect(() => {
    if (title) document.title = title;
    return () => {
      document.title = "Unbottle";
    };
  }, [title]);
}
