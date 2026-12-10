import { useQueryClient } from "@tanstack/react-query";
import { useCallback, useEffect, useLayoutEffect, useRef, useState, type RefObject } from "react";
import { endView, recheck } from "./identity";
import { applyLiveEvent, type LiveEvent } from "./live";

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
      src.addEventListener("signed-out", () => {
        closed = true;
        src.close();
        endView(qc);
      });
      src.onmessage = (e) => {
        try {
          void applyLiveEvent(qc, JSON.parse(e.data) as LiveEvent);
        } catch {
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

export function safeHref(url?: string): string | undefined {
  if (!url) return undefined;
  try {
    const u = new URL(url, window.location.origin);
    if (u.protocol === "http:" || u.protocol === "https:") return u.href;
  } catch {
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
  }, deps);
}

export function useEvent<A extends unknown[], R>(fn: (...args: A) => R): (...args: A) => R {
  const ref = useRef(fn);
  ref.current = fn;
  return useCallback((...args: A) => ref.current(...args), []);
}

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
      }
    },
    [key],
  );
  return [v, set];
}

export function useStoredChoice<T extends string>(key: string, choices: readonly T[], initial: T): [T, (v: T) => void] {
  const [v, setV] = useState(() => {
    try {
      const s = localStorage.getItem(key);
      return choices.find((c) => c === s) ?? initial;
    } catch {
      return initial;
    }
  });
  const set = useCallback(
    (next: T) => {
      setV(next);
      try {
        localStorage.setItem(key, next);
      } catch {
      }
    },
    [key],
  );
  return [v, set];
}

export function useAtLeastWide(min: number): [boolean, (el: HTMLElement) => () => void] {
  const [wide, setWide] = useState(() => window.innerWidth >= min * 1.25);
  const attach = useCallback(
    (el: HTMLElement) => {
      const measure = () => setWide(el.clientWidth >= min);
      measure();
      const ro = new ResizeObserver(measure);
      ro.observe(el);
      return () => ro.disconnect();
    },
    [min],
  );
  return [wide, attach];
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

export function useKeepOnScreen(ref: RefObject<HTMLElement | null>, open = true) {
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    const clip = el.closest<HTMLElement>(".diff-pane, .diff-scroll");
    const scroller = el.closest<HTMLElement>(".diff-scroll");
    const dock = el.closest<HTMLElement>(".doc-dock");
    const fit = () => {
      el.style.translate = "";
      const r = el.getBoundingClientRect();
      const box = clip?.getBoundingClientRect();
      const rightEdge = Math.min(document.documentElement.clientWidth - 8, box ? box.right - 8 : Infinity);
      const leftEdge = Math.max(8, box ? box.left + 8 : 8);
      const over = r.right - rightEdge;
      if (over > 0) el.style.translate = `${-Math.min(over, Math.max(0, r.left - leftEdge))}px 0`;
    };
    fit();
    const ro = clip ? new ResizeObserver(fit) : null;
    if (ro && clip) ro.observe(clip);
    const mo = dock ? new MutationObserver(fit) : null;
    if (mo && dock) mo.observe(dock, { attributes: true, attributeFilter: ["class"] });
    scroller?.addEventListener("scroll", fit, { passive: true });
    window.addEventListener("resize", fit);
    return () => {
      ro?.disconnect();
      mo?.disconnect();
      scroller?.removeEventListener("scroll", fit);
      window.removeEventListener("resize", fit);
    };
  }, [ref, open]);
}

export function useFocusDialog(ref: RefObject<HTMLElement | null>, open = true) {
  useEffect(() => {
    if (!open) return;
    const el = ref.current;
    if (!el || el.contains(document.activeElement)) return;
    const first = el.querySelector<HTMLElement>('button:not([disabled]), [href], input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])');
    (first ?? el).focus();
  }, [ref, open]);
}

export function useDismissable() {
  const [open, setOpen] = useState(false);
  const root = useRef<HTMLDivElement>(null);
  const trigger = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    if (!open) return;
    const down = (e: MouseEvent) => root.current && !root.current.contains(e.target as Node) && setOpen(false);
    const key = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return;
      const nested = [...(root.current?.querySelectorAll('[aria-controls][aria-expanded="true"]') ?? [])].some((el) => el !== trigger.current);
      if (nested) return;
      trigger.current?.focus();
      setOpen(false);
    };
    document.addEventListener("mousedown", down);
    document.addEventListener("keydown", key);
    return () => {
      document.removeEventListener("mousedown", down);
      document.removeEventListener("keydown", key);
    };
  }, [open]);
  return { open, setOpen, root, trigger };
}

export function useTitle(title: string | undefined) {
  useEffect(() => {
    if (title) document.title = title;
    return () => {
      document.title = "Unbottle";
    };
  }, [title]);
}
