import { useEffect, useRef } from "react";
import { req, type Check, type DiffManifest, type Line, type RequiredCheck, type RevisionId } from "./api";

export type Person = { id: number; name: string };
export type Blocker = "conflict" | "protected_branch" | "target_not_found" | "nothing_to_land" | "review_outdated" | "review_not_ready" | "checks_required";

export type Overlap = { change: string; title: string; owner: Person; paths: string[]; pathsTruncated: boolean };

export type ChangeStatus = {
  tip: string;
  targetExists: boolean;
  upToDate: boolean;
  mergeable: boolean;
  conflicts: string[];
  conflictsTruncated: boolean;
  overlaps: Overlap[];
  overlapsTruncated: boolean;
  landable: boolean;
  blockers: Blocker[];
  requiredChecks?: RequiredCheck[];
};

export type ChangeReview = {
  pr: number;
  state: "open" | "closed" | "merged";
  revision: RevisionId;
  changeHead: string;
  moved: boolean;
  newerSaves: number;
};

export type ChangeChecks = { head: string; view: Check[] };

export type Change = {
  id: string;
  repo: string;
  target: string;
  owner: Person;
  isOwner: boolean;
  title: string;
  description: string;
  state: "open" | "landed" | "abandoned";
  base: string;
  head: string;
  saves: number;
  landedCommit?: string;
  createdAt: string;
  updatedAt: string;
  closedAt?: string;
  status?: ChangeStatus;
  review?: ChangeReview | null;
};

export type IndexStatus = {
  upToDate: boolean;
  mergeable: boolean;
  conflictCount: number;
  overlapCount: number;
  landable: boolean;
  blockers: Blocker[];
};

export type IndexRow = {
  id: string;
  target: string;
  owner: Person;
  isOwner: boolean;
  title: string;
  state: "open";
  head: string;
  saves: number;
  createdAt: string;
  updatedAt: string;
  touched: number;
  paths: string[];
  pathsTruncated: boolean;
  status: IndexStatus;
};

export type SharedFile = { path: string; count: number; changes: string[]; truncated: boolean };
export type LandedRow = { id: string; title: string; owner: Person; landedCommit: string; closedAt: string };

export type Summary = {
  target: string;
  open: number;
  landedLastHour: number;
  targets: { target: string; open: number }[];
  files: SharedFile[];
  filesNext: string | null;
  landed: LandedRow[];
};

export type ChangeIndex = { changes: IndexRow[]; summary: Summary; truncated: boolean };
type IndexPage = { changes: IndexRow[]; nextBefore: string | null; summary: Summary };
export type Lookup = { touching?: string; path?: string; files?: string; filesAfter?: string };
export type LookupAnswer = { touching?: string[]; pathChanges?: string[]; summary: Summary };

export type LandAnswer = { change: Change; commit: string; replayed: boolean };
export type ReviewAnswer = { change: Change; pr: number; revision: RevisionId; created: boolean; updated: boolean };

let visibleWait: Promise<void> | null = null;
function whenVisible(): Promise<void> {
  if (typeof document === "undefined" || document.visibilityState !== "hidden") return Promise.resolve();
  if (!visibleWait) {
    visibleWait = new Promise((resolve) => {
      const shown = () => {
        if (document.visibilityState === "hidden") return;
        document.removeEventListener("visibilitychange", shown);
        visibleWait = null;
        resolve();
      };
      document.addEventListener("visibilitychange", shown);
    });
  }
  return visibleWait;
}

async function read<T>(path: string) {
  await whenVisible();
  return req<T>("GET", path);
}

const repoPath = (repo: string) => `/api/repos/${encodeURIComponent(repo)}/changes`;
const INDEX_PAGE = 5000;
const INDEX_PAGES = 20;

export const changesApi = {
  capability: () => read<{ enabled: boolean }>("/api/changes"),
  index: async (repo: string, target: string): Promise<ChangeIndex> => {
    const changes: IndexRow[] = [];
    let summary: Summary | undefined;
    let before = "";
    for (let page = 0; page < INDEX_PAGES; page++) {
      const q = new URLSearchParams({ view: "index", target, limit: String(INDEX_PAGE) });
      if (before) q.set("before", before);
      const res = await read<IndexPage>(`${repoPath(repo)}?${q}`);
      changes.push(...res.changes);
      summary ??= res.summary;
      if (!res.nextBefore) return { changes, summary: summary!, truncated: false };
      before = res.nextBefore;
    }
    return { changes, summary: summary!, truncated: true };
  },
  lookup: (repo: string, target: string, l: Lookup) => {
    const q = new URLSearchParams({ view: "index", target, limit: "1" });
    for (const [k, v] of Object.entries(l)) if (v) q.set(k, v);
    return read<LookupAnswer>(`${repoPath(repo)}?${q}`);
  },
  change: (repo: string, id: string) => read<Change>(`${repoPath(repo)}/${encodeURIComponent(id)}`),
  checks: (repo: string, id: string) => read<ChangeChecks>(`${repoPath(repo)}/${encodeURIComponent(id)}/checks`),
  diff: (repo: string, id: string, head: string) => read<DiffManifest>(`${repoPath(repo)}/${encodeURIComponent(id)}/diff?${new URLSearchParams({ head })}`),
  hunks: (repo: string, id: string, ids: string[], head: string) =>
    read<Record<string, Line[]>>(`${repoPath(repo)}/${encodeURIComponent(id)}/hunks?${new URLSearchParams({ ids: ids.join(","), head })}`),
  land: (repo: string, id: string, expectedHead: string) => req<LandAnswer>("POST", `${repoPath(repo)}/${encodeURIComponent(id)}/land`, { expectedHead }),
  abandon: (repo: string, id: string) => req<Change>("POST", `${repoPath(repo)}/${encodeURIComponent(id)}/abandon`),
  requestReview: (repo: string, id: string, expectedHead: string) => req<ReviewAnswer>("POST", `${repoPath(repo)}/${encodeURIComponent(id)}/review`, { expectedHead }),
};

const PRELOAD_LINES = 20_000;

export async function loadDiff(repo: string, id: string, head: string) {
  const manifest = await changesApi.diff(repo, id, head);
  const lines = new Map<string, Line[]>();
  if (manifest.lines <= PRELOAD_LINES) {
    const ids = manifest.files.flatMap((f) => f.hunks.map((h) => h.id));
    for (let i = 0; i < ids.length; i += 200) {
      const got = await changesApi.hunks(repo, id, ids.slice(i, i + 200), manifest.to);
      for (const [k, v] of Object.entries(got)) lines.set(k, v);
    }
  }
  return { manifest, lines };
}

const listeners = new Set<() => void>();

export function announceChanges() {
  for (const fn of listeners) fn();
}

export function onChangesEvent(fn: () => void) {
  listeners.add(fn);
  return () => void listeners.delete(fn);
}

export type LiveClock = {
  now: () => number;
  hidden: () => boolean;
  later: (fn: () => void, ms: number) => unknown;
  cancel: (handle: unknown) => void;
};

export class LiveRefetch {
  private running = false;
  private dirty = false;
  private stopped = false;
  private timer: unknown = null;
  private last: number;

  constructor(
    private refetch: () => Promise<unknown>,
    private opts: { poll: number; gap: number },
    private clock: LiveClock,
  ) {
    this.last = clock.now();
  }

  event = () => void this.run();

  tick = () => {
    if (this.clock.now() - this.last >= this.opts.poll) void this.run();
  };

  visible = () => {
    if (!this.clock.hidden() && (this.dirty || this.clock.now() - this.last >= this.opts.poll)) void this.run();
  };

  stop() {
    this.stopped = true;
    if (this.timer !== null) this.clock.cancel(this.timer);
  }

  private async run(): Promise<void> {
    if (this.stopped) return;
    if (this.clock.hidden() || this.running) {
      this.dirty = true;
      return;
    }
    const wait = this.last + this.opts.gap - this.clock.now();
    if (wait > 0) {
      this.timer ??= this.clock.later(() => {
        this.timer = null;
        void this.run();
      }, wait);
      return;
    }
    this.running = true;
    this.dirty = false;
    await this.refetch().catch(() => undefined);
    this.running = false;
    this.last = this.clock.now();
    if (this.dirty) await this.run();
  }
}

export function refreshGap(open: number) {
  const thousands = Math.max(0, Math.ceil((open - 1000) / 1000));
  return Math.min(30_000, 5_000 + thousands * 5_000);
}

const browserClock: LiveClock = {
  now: () => Date.now(),
  hidden: () => document.visibilityState === "hidden",
  later: (fn, ms) => window.setTimeout(fn, ms),
  cancel: (h) => window.clearTimeout(h as number),
};

export function useLiveRefetch(refetch: () => Promise<unknown>, { poll, gap }: { poll: number; gap: number }) {
  const latest = useRef(refetch);
  latest.current = refetch;
  useEffect(() => {
    const live = new LiveRefetch(() => latest.current(), { poll, gap }, browserClock);
    const tick = window.setInterval(live.tick, Math.min(poll, 1000));
    const unsubscribe = onChangesEvent(live.event);
    document.addEventListener("visibilitychange", live.visible);
    return () => {
      live.stop();
      unsubscribe();
      document.removeEventListener("visibilitychange", live.visible);
      window.clearInterval(tick);
    };
  }, [poll, gap]);
}

const blockerOrder: Blocker[] = ["conflict", "target_not_found", "nothing_to_land", "review_outdated", "review_not_ready", "protected_branch", "checks_required"];

export type Standing = "ready" | Blocker;

export function standingOf(s: { landable: boolean; blockers: Blocker[] }): Standing {
  if (s.landable) return "ready";
  return blockerOrder.find((b) => s.blockers.includes(b)) ?? s.blockers[0] ?? "conflict";
}

export function standingLabel(s: Standing, target: string) {
  switch (s) {
    case "ready":
      return "No blockers reported";
    case "conflict":
      return `Conflicts with ${target}`;
    case "target_not_found":
      return `${target} is gone`;
    case "nothing_to_land":
      return "Nothing to land yet";
    case "protected_branch":
      return "Blocked by branch protection";
    case "review_outdated":
      return "Review is behind the change";
    case "review_not_ready":
      return "Review not ready to land";
    case "checks_required":
      return "Waiting for required checks";
  }
}
