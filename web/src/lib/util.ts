import { useQueryClient } from "@tanstack/react-query";
import { useEffect } from "react";
import DOMPurify from "dompurify";
import { marked } from "marked";

// One EventSource for the app; server events invalidate exactly the queries they affect.
export function useLiveUpdates() {
  const qc = useQueryClient();
  useEffect(() => {
    const es = new EventSource("/api/events");
    es.onmessage = (e) => {
      const ev = JSON.parse(e.data) as { type: string; pr?: number };
      switch (ev.type) {
        case "repos":
          qc.invalidateQueries({ queryKey: ["repos"] });
          qc.invalidateQueries({ queryKey: ["prs"] });
          break;
        case "pr":
          qc.invalidateQueries({ queryKey: ["prs"] });
          qc.invalidateQueries({ queryKey: ["pr", ev.pr] });
          qc.invalidateQueries({ queryKey: ["status", ev.pr] });
          break;
        case "status":
          qc.invalidateQueries({ queryKey: ["status", ev.pr] });
          break;
        case "comments":
          qc.invalidateQueries({ queryKey: ["comments", ev.pr] });
          qc.invalidateQueries({ queryKey: ["reviews", ev.pr] });
          qc.invalidateQueries({ queryKey: ["status", ev.pr] });
          break;
        case "media":
          qc.invalidateQueries({ queryKey: ["media", ev.pr] });
          break;
        case "walkthrough":
          qc.invalidateQueries({ queryKey: ["walkthrough", ev.pr] });
          qc.invalidateQueries({ queryKey: ["proposals", ev.pr] });
          break;
      }
    };
    return () => es.close();
  }, [qc]);
}

export function markdown(src: string): string {
  return DOMPurify.sanitize(marked.parse(src, { async: false, gfm: true, breaks: true }) as string);
}

export function short(sha?: string) {
  return sha ? sha.slice(0, 7) : "";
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
