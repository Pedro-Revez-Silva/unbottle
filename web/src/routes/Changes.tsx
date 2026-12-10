import { keepPreviousData, useInfiniteQuery, useMutation, useQuery, useQueryClient, type UseQueryResult } from "@tanstack/react-query";
import { Link, useNavigate, useParams, useSearch } from "@tanstack/react-router";
import { useWindowVirtualizer } from "@tanstack/react-virtual";
import { useDeferredValue, useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { DiffView } from "../components/DiffView";
import { Icon, type IconName } from "../components/Icons";
import { ApiError, type Annotation, type DiffManifest, type RepoInfo, type Section } from "../lib/api";
import { ChecksList } from "../components/Checks";
import { RefusedChecks, RequiredChecksList, checksRefusal, refusedBlockers } from "../components/RequiredChecks";
import {
  changesApi,
  loadDiff,
  standingLabel,
  standingOf,
  refreshGap,
  useLiveRefetch,
  type Change,
  type ChangeIndex,
  type ChangeReview,
  type IndexRow,
  type LandAnswer,
  type Lookup,
  type SharedFile,
  type Standing,
} from "../lib/changes";
import { useLineLoader } from "../lib/hunks";
import { markdown } from "../lib/markdown";
import { ago, short, useMediaQuery } from "../lib/util";
import { LoadError, RepoShell } from "./Repo";
import { PageNotFound } from "../components/NotFound";
import "./changes.css";

export type ChangesSearch = { target?: string; show?: Filter; q?: string; by?: "file"; path?: string };
type Filter = "mine" | "blocked" | "overlapping";

const CHANGE_POLL = 4_000;
const CHANGE_GAP = 1_000;
const FRESH_MS = 2_500;

export function useChangesCapability() {
  return useQuery({ queryKey: ["changes", "capability"], queryFn: changesApi.capability, staleTime: Infinity, retry: false });
}

export const changesEligible = (r: RepoInfo) => r.native && r.authority === "local";

function ChangesFrame({ name, children }: { name: string; children: (r: RepoInfo) => ReactNode }) {
  const cap = useChangesCapability();
  if (cap.isPending)
    return (
      <div className="boot" aria-busy="true">
        <span className="spinner" aria-label="Loading" />
      </div>
    );
  if (!cap.data?.enabled) return <PageNotFound />;
  return (
    <RepoShell name={name} tab="changes">
      {(r) => <Eligible r={r}>{children}</Eligible>}
    </RepoShell>
  );
}

const notHosted = new ApiError(404, "not found");

function Eligible({ r, children }: { r: RepoInfo; children: (r: RepoInfo) => ReactNode }) {
  if (!changesEligible(r)) return <LoadError what="changes" error={notHosted} retry={noop} busy={false} />;
  return <>{children(r)}</>;
}

export function ChangesPage() {
  const { name } = useParams({ strict: false }) as { name: string };
  return <ChangesFrame name={name}>{(r) => <ChangesView r={r} />}</ChangesFrame>;
}

export function ChangePage() {
  const { name, change } = useParams({ strict: false }) as { name: string; change: string };
  return <ChangesFrame name={name}>{(r) => <ChangeDetail key={change} r={r} id={change} />}</ChangesFrame>;
}

const glyph: Record<Standing, IconName> = { ready: "minus", conflict: "x", nothing_to_land: "circle", protected_branch: "lock", target_not_found: "circle-alert", review_outdated: "refresh-cw", review_not_ready: "ban", checks_required: "circle-dashed" };

export function StatePill({ standing, target, label }: { standing: Standing; target: string; label?: string }) {
  return (
    <span className={`ch-state ch-${standing}`} data-standing={standing}>
      <span className="ch-glyph" aria-hidden>
        <Icon name={glyph[standing]} size={12} strokeWidth={2} />
      </span>
      {label ?? standingLabel(standing, target)}
    </span>
  );
}

function plural(n: number, one: string, many = `${one}s`) {
  return `${n.toLocaleString()} ${n === 1 ? one : many}`;
}

function signature(r: IndexRow) {
  return `${r.updatedAt}|${standingOf(r.status)}|${r.status.overlapCount}`;
}

function useFresh(rows: IndexRow[] | undefined) {
  const seen = useRef<Map<string, string> | null>(null);
  const [fresh, setFresh] = useState<Set<string>>(() => new Set());
  useEffect(() => {
    if (!rows) return;
    const prev = seen.current;
    const next = new Map(rows.map((r) => [r.id, signature(r)]));
    seen.current = next;
    if (!prev) return;
    const changed = new Set<string>();
    for (const [id, sig] of next) if (prev.get(id) !== sig) changed.add(id);
    if (!changed.size) return;
    setFresh(changed);
    const t = window.setTimeout(() => setFresh(new Set()), FRESH_MS);
    return () => window.clearTimeout(t);
  }, [rows]);
  return fresh;
}

function ChangesView({ r }: { r: RepoInfo }) {
  const search = useSearch({ strict: false }) as ChangesSearch;
  const navigate = useNavigate();
  const target = search.target || r.defaultBranch || "main";
  const index = useChangesIndex(r.name, target);
  const [updated, setUpdated] = useState(() => Date.now());
  useEffect(() => {
    if (index.dataUpdatedAt) setUpdated(index.dataUpdatedAt);
  }, [index.dataUpdatedAt]);
  const set = (next: Partial<ChangesSearch>) =>
    navigate({ to: "/repos/$name/changes", params: { name: r.name }, search: { ...search, ...next }, replace: true });
  const [text, setTextState] = useState(search.q ?? "");
  const urlTimer = useRef(0);
  const setText = (value: string) => {
    setTextState(value);
    window.clearTimeout(urlTimer.current);
    urlTimer.current = window.setTimeout(() => set({ q: value.trim() || undefined }), 300);
  };
  useEffect(() => () => window.clearTimeout(urlTimer.current), []);
  const q = useDeferredValue(text.trim().toLowerCase());

  const data = index.data;
  const sorted = useMemo(() => {
    if (!data) return [];
    const landed = new Set(data.summary.landed.map((l) => l.id));
    return data.changes
      .filter((c) => !landed.has(c.id))
      .sort((a, b) => (a.updatedAt === b.updatedAt ? (a.id < b.id ? 1 : -1) : a.updatedAt < b.updatedAt ? 1 : -1));
  }, [data]);
  const version = index.dataUpdatedAt;
  const needsServerSearch = !!q && search.by !== "file" && sorted.some((c) => c.pathsTruncated);
  const touching = useLookup(r.name, target, { touching: q }, version, needsServerSearch);
  const touchingIds = useMemo(() => new Set(needsServerSearch ? (touching.data?.touching ?? []) : []), [needsServerSearch, touching.data]);
  const onPath = useLookup(r.name, target, { path: search.path }, version, !!search.path);
  const pathIds = useMemo(() => (search.path ? new Set(onPath.data?.pathChanges ?? []) : null), [search.path, onPath.data]);
  const files = useSharedFiles(r.name, target, q, version, !!data && search.by === "file");
  const byId = useMemo(() => new Map(sorted.map((c) => [c.id, c])), [sorted]);
  const counts = useMemo(
    () => ({
      all: sorted.length,
      mine: sorted.filter((c) => c.isOwner).length,
      blocked: sorted.filter((c) => !c.status.landable).length,
      overlapping: sorted.filter((c) => c.status.overlapCount > 0).length,
    }),
    [sorted],
  );
  const shown = useMemo(() => {
    const show = search.show;
    return sorted.filter((c) => {
      if (show === "mine" && !c.isOwner) return false;
      if (show === "blocked" && c.status.landable) return false;
      if (show === "overlapping" && c.status.overlapCount === 0) return false;
      if (pathIds && !pathIds.has(c.id)) return false;
      if (!q) return true;
      return c.title.toLowerCase().includes(q) || c.paths.some((p) => p.toLowerCase().includes(q)) || touchingIds.has(c.id);
    });
  }, [sorted, search.show, q, touchingIds, pathIds]);
  const fresh = useFresh(data?.changes);
  const targets = useMemo(() => {
    const list = data?.summary.targets ?? [];
    const names = new Set([r.defaultBranch || "main", target, ...list.map((t) => t.target)]);
    const def = r.defaultBranch || "main";
    return [...names].sort((a, b) => (a === def ? -1 : b === def ? 1 : a.localeCompare(b))).map((t) => ({ target: t, open: list.find((x) => x.target === t)?.open ?? 0 }));
  }, [data, r.defaultBranch, target]);

  return (
    <section className="ch-view" aria-label="Changes">
      <div className="ch-top">
        <Summary data={data} counts={counts} updated={updated} fetching={index.isFetching} failed={!!index.error && !!data} target={target} />
        {targets.length > 1 && (
          <label className="ch-target small">
            <span className="muted">Target branch</span>
            <select value={target} onChange={(e) => set({ target: e.target.value === (r.defaultBranch || "main") ? undefined : e.target.value })}>
              {targets.map((t) => (
                <option key={t.target} value={t.target}>
                  {t.target} ({t.open.toLocaleString()} open)
                </option>
              ))}
            </select>
          </label>
        )}
      </div>
      <div className="ch-controls">
        <div className="ch-seg" role="group" aria-label="View">
          <button type="button" aria-pressed={search.by !== "file"} onClick={() => set({ by: undefined })}>
            Changes
          </button>
          <button type="button" aria-pressed={search.by === "file"} onClick={() => set({ by: "file" })}>
            By file
          </button>
        </div>
        {search.by !== "file" && (
          <div className="ch-seg" role="group" aria-label="Show">
            {(
              [
                [undefined, "All", counts.all],
                ["mine", "Mine", counts.mine],
                ["blocked", "Cannot land", counts.blocked],
                ["overlapping", "Overlapping", counts.overlapping],
              ] as const
            ).map(([key, label, n]) => (
              <button key={label} type="button" aria-pressed={search.show === key} onClick={() => set({ show: key })}>
                {label} <span className="ch-count">{n.toLocaleString()}</span>
              </button>
            ))}
          </div>
        )}
        {search.by !== "file" && data && (search.show || q) && (
          <span className="muted small" aria-live="polite">
            {shown.length.toLocaleString()} shown
          </span>
        )}
        <input
          className="ch-filter"
          type="search"
          aria-label={search.by === "file" ? "Filter by path" : "Filter by title or path"}
          placeholder={search.by === "file" ? "Filter by path" : "Filter by title or path"}
          value={text}
          onChange={(e) => setText(e.target.value)}
        />
      </div>
      <div className="ch-layout">
        <div className="ch-main">
          {index.isPending && <RowsSkeleton />}
          {index.error && !data && <LoadError what="the changes" error={index.error} retry={() => index.refetch()} busy={index.isFetching} />}
          {data && search.by === "file" && !files.data && !files.error && <RowsSkeleton />}
          {data && search.by === "file" && !files.data && files.error && (
            <LoadError what="the shared paths" error={files.error} retry={() => files.refetch()} busy={files.isFetching} />
          )}
          {data && search.by === "file" && files.data && (
            <ByFile
              r={r}
              files={files.data.pages.flatMap((p) => p.files)}
              more={files.hasNextPage ? () => void files.fetchNextPage() : undefined}
              loading={files.isFetchingNextPage}
              byId={byId}
              q={q}
              target={target}
              onList={(path) => {
                window.clearTimeout(urlTimer.current);
                setTextState("");
                set({ by: undefined, show: undefined, q: undefined, path });
              }}
            />
          )}
          {data && search.by !== "file" && search.path && (
            <p className="ch-path-filter small" role="status">
              Changes touching <code>{search.path}</code>
              {onPath.data && ` · ${(onPath.data.pathChanges ?? []).length.toLocaleString()}`}
              <button type="button" className="link small" onClick={() => set({ path: undefined })}>
                Show all
              </button>
            </p>
          )}
          {data?.truncated && (
            <p className="muted small" role="note">
              Showing the {data.changes.length.toLocaleString()} most recently created of {data.summary.open.toLocaleString()} open changes.
            </p>
          )}
          {data && search.by !== "file" && sorted.length === 0 && (
            <div className="empty-card">
              <strong>No open changes on {target}</strong>
              <span>Agents create changes through the REST API or MCP; they appear here as soon as they do.</span>
            </div>
          )}
          {data && search.by !== "file" && sorted.length > 0 && shown.length === 0 && (
            <div className="empty-card">
              <strong>No open changes match</strong>
              <button
                type="button"
                onClick={() => {
                  setText("");
                  set({ show: undefined, q: undefined, path: undefined });
                }}
              >
                Clear filters
              </button>
            </div>
          )}
          {data && search.by !== "file" && shown.length > 0 && <ChangeRows r={r} rows={shown} fresh={fresh} target={target} />}
        </div>
        {data && <Landed r={r} data={data} />}
      </div>
    </section>
  );
}

function useChangesIndex(repo: string, target: string) {
  const index = useQuery({
    queryKey: ["changes", repo, "index", target],
    queryFn: () => changesApi.index(repo, target),
    staleTime: 0,
    refetchOnReconnect: false,
  });
  const gap = refreshGap(index.data?.changes.length ?? 0);
  useLiveRefetch(() => index.refetch({ cancelRefetch: false }), { poll: gap, gap });
  return index;
}

function useLookup(repo: string, target: string, l: Lookup, version: number, enabled: boolean) {
  const term = JSON.stringify(l);
  return useQuery({
    queryKey: ["changes", repo, "lookup", target, term, version],
    queryFn: () => changesApi.lookup(repo, target, l),
    enabled,
    staleTime: Infinity,
    refetchOnReconnect: false,
    placeholderData: (previous, previousQuery) => (previousQuery?.queryKey[4] === term ? previous : undefined),
  });
}

function useSharedFiles(repo: string, target: string, q: string, version: number, enabled: boolean) {
  const files = useInfiniteQuery({
    queryKey: ["changes", repo, "files", target, q],
    queryFn: ({ pageParam }) => changesApi.lookup(repo, target, { files: q, filesAfter: pageParam }).then((a) => a.summary),
    initialPageParam: "",
    getNextPageParam: (last) => last.filesNext ?? undefined,
    enabled,
    staleTime: Infinity,
    refetchOnReconnect: false,
  });
  const refetch = files.refetch;
  useEffect(() => {
    if (enabled && version) void refetch({ cancelRefetch: false });
  }, [enabled, version, refetch]);
  return files;
}

function Summary({
  data,
  counts,
  updated,
  fetching,
  failed,
  target,
}: {
  data?: ChangeIndex;
  counts: { all: number; blocked: number };
  updated: number;
  fetching: boolean;
  failed: boolean;
  target: string;
}) {
  const [, tick] = useState(0);
  useEffect(() => {
    const t = window.setInterval(() => tick((n) => n + 1), 5_000);
    return () => window.clearInterval(t);
  }, []);
  return (
    <p className="ch-summary" aria-label="Summary">
      {data ? (
        <>
          <span>
            <strong>{counts.all.toLocaleString()}</strong> open on <code>{target}</code>
          </span>
          <span>
            <strong>{counts.blocked.toLocaleString()}</strong> with blockers reported
          </span>
          <span>
            <strong>{data.summary.landedLastHour.toLocaleString()}</strong> landed in the last hour
          </span>
        </>
      ) : (
        <span className="muted">Loading changes…</span>
      )}
      <span className={`ch-live ${failed ? "ch-live-off" : ""}`} title={`Updated ${new Date(updated).toLocaleTimeString()}`} data-fetching={fetching || undefined}>
        <span className="ch-dot" aria-hidden />
        {failed ? "Reconnecting…" : "Live"}
      </span>
    </p>
  );
}

function RowsSkeleton() {
  return (
    <div className="ch-rows" aria-busy="true" aria-label="Loading changes">
      {Array.from({ length: 6 }, (_, i) => (
        <div key={i} className="ch-row ch-row-skeleton">
          <span className="skeleton" />
        </div>
      ))}
    </div>
  );
}

function ChangeRows({ r, rows, fresh, target }: { r: RepoInfo; rows: IndexRow[]; fresh: Set<string>; target: string }) {
  const listRef = useRef<HTMLDivElement>(null);
  const narrow = useMediaQuery("(max-width: 640px)");
  const rowH = narrow ? 86 : 52;
  const [margin, setMargin] = useState(0);
  useLayoutEffect(() => {
    const measure = () => setMargin(listRef.current ? listRef.current.getBoundingClientRect().top + window.scrollY : 0);
    measure();
    window.addEventListener("resize", measure);
    return () => window.removeEventListener("resize", measure);
  }, []);
  const v = useWindowVirtualizer({ count: rows.length, estimateSize: () => rowH, overscan: 8, scrollMargin: margin, getItemKey: (i) => rows[i].id });
  useEffect(() => {
    v.measure();
  }, [rowH, v]);
  return (
    <div className="ch-rows" ref={listRef} role="list" aria-label="Open changes" style={{ height: v.getTotalSize() }}>
      {v.getVirtualItems().map((it) => {
        const c = rows[it.index];
        return (
          <div
            key={c.id}
            role="listitem"
            className={`ch-row ${fresh.has(c.id) ? "ch-fresh" : ""}`}
            style={{ height: rowH, transform: `translateY(${it.start - margin}px)` }}
            data-change={c.id}
          >
            <ChangeRow r={r} c={c} target={target} />
          </div>
        );
      })}
    </div>
  );
}

function ChangeRow({ r, c, target }: { r: RepoInfo; c: IndexRow; target: string }) {
  const standing = standingOf(c.status);
  return (
    <Link className="ch-link" to="/repos/$name/changes/$change" params={{ name: r.name, change: c.id }}>
      <span className="ch-cell-state">
        <StatePill standing={standing} target={target} />
      </span>
      <span className="ch-cell-title">
        <span className="ch-title">{c.title}</span>
        <span className="ch-owner muted small">{c.owner.name}</span>
      </span>
      <span className="ch-cell-meta muted small">
        <span className="ch-files">{plural(c.touched, "file")}</span>
        <span className={`ch-overlaps ${c.status.overlapCount ? "ch-has-overlaps" : ""}`}>
          {c.status.overlapCount ? `overlaps ${plural(c.status.overlapCount, "change")}` : "no overlaps"}
        </span>
      </span>
      <time className="ch-ago muted small" dateTime={c.updatedAt} title={new Date(c.updatedAt).toLocaleString()}>
        {ago(c.updatedAt)}
      </time>
    </Link>
  );
}

const CHIPS = 8;

type ByFileProps = {
  r: RepoInfo;
  files: SharedFile[];
  more?: () => void;
  loading: boolean;
  byId: Map<string, IndexRow>;
  q: string;
  target: string;
  onList: (path: string) => void;
};

function ByFile({ r, files, more, loading, byId, q, target, onList }: ByFileProps) {
  const sentinel = useRef<HTMLDivElement>(null);
  useEffect(() => {
    const el = sentinel.current;
    if (!el || !more) return;
    const io = new IntersectionObserver((entries) => entries.some((e) => e.isIntersecting) && more(), { rootMargin: "400px" });
    io.observe(el);
    return () => io.disconnect();
  }, [more]);
  if (files.length === 0)
    return (
      <div className="empty-card">
        <strong>{q ? "No shared path matches" : "No file is touched by more than one open change"}</strong>
        {!q && <span>When two changes save the same path, it appears here with both of them.</span>}
      </div>
    );
  return (
    <>
      <ul className="ch-files-list" aria-label="Files touched by more than one change">
        {files.map((f) => (
          <SharedPath key={f.path} r={r} f={f} byId={byId} target={target} onList={onList} />
        ))}
      </ul>
      {more && (
        <div className="row-end" ref={sentinel}>
          <button type="button" onClick={more} disabled={loading}>
            {loading ? "Loading more paths…" : "Show more paths"}
          </button>
        </div>
      )}
    </>
  );
}

function SharedPath({ r, f, byId, target, onList }: { r: RepoInfo; f: SharedFile; byId: Map<string, IndexRow>; target: string; onList: (path: string) => void }) {
  const [open, setOpen] = useState(false);
  const list = open ? f.changes : f.changes.slice(0, CHIPS);
  return (
    <li className="ch-file">
      <div className="ch-file-head">
        <code className="ch-path">{f.path}</code>
        <span className="muted small">{plural(f.count, "change")}</span>
        <button type="button" className="link small" onClick={() => onList(f.path)}>
          List all {f.count.toLocaleString()}
        </button>
      </div>
      <ul className="ch-chips" aria-label={`Changes touching ${f.path}`}>
        {list.map((id) => {
          const c = byId.get(id);
          const standing = c ? standingOf(c.status) : "ready";
          return (
            <li key={id}>
              <Link className={`ch-chip ch-${standing}`} to="/repos/$name/changes/$change" params={{ name: r.name, change: id }} title={c ? standingLabel(standing, target) : undefined}>
                <span className="ch-glyph" aria-hidden>
                  <Icon name={c ? glyph[standing] : "circle-dashed"} size={12} strokeWidth={2} />
                </span>
                <span className="ch-chip-title">{c?.title ?? id}</span>
                <span className="sr-only">: {c ? standingLabel(standing, target) : "loading"}</span>
              </Link>
            </li>
          );
        })}
        {f.changes.length > CHIPS && (
          <li>
            <button type="button" className="link small" onClick={() => setOpen(!open)}>
              {open ? "Show fewer" : `+${(f.changes.length - CHIPS).toLocaleString()} more`}
            </button>
          </li>
        )}
      </ul>
      {f.truncated && <p className="muted small">{(f.count - f.changes.length).toLocaleString()} more not shown here; List all shows every one.</p>}
    </li>
  );
}

function Landed({ r, data }: { r: RepoInfo; data: ChangeIndex }) {
  const narrow = useMediaQuery("(max-width: 900px)");
  const list = data.summary.landed;
  const body =
    list.length === 0 ? (
      <p className="muted small">Nothing has landed on {data.summary.target} through changes yet.</p>
    ) : (
      <ol className="ch-landed" aria-label="Recently landed changes">
        {list.map((l) => (
          <li key={l.id}>
            <Link className="ch-landed-title" to="/repos/$name/changes/$change" params={{ name: r.name, change: l.id }}>
              {l.title}
            </Link>
            <span className="muted small">
              {l.owner.name} ·{" "}
              <time dateTime={l.closedAt} title={new Date(l.closedAt).toLocaleString()}>
                {ago(l.closedAt)}
              </time>{" "}
              ·{" "}
              <Link to="/repos/$name/history" params={{ name: r.name }} search={{ rev: l.landedCommit }} className="sha" aria-label={`Commit ${short(l.landedCommit)} in history`}>
                {short(l.landedCommit)}
              </Link>
            </span>
          </li>
        ))}
      </ol>
    );
  if (narrow)
    return (
      <details className="ch-aside">
        <summary>Recently landed ({list.length})</summary>
        {body}
      </details>
    );
  return (
    <aside className="ch-aside" aria-label="Recently landed">
      <h2>Recently landed</h2>
      {body}
    </aside>
  );
}

function standsSentence(ch: Change) {
  const s = ch.status!;
  const t = ch.target;
  if (!s.targetExists) return `${t} doesn't exist any more, so this change has nowhere to land.`;
  const where = s.upToDate ? `based on ${t} at ${short(ch.base)}, its tip` : `based on ${t} at ${short(ch.base)}; ${t} has moved since (now ${short(s.tip)})`;
  const merge = s.mergeable
    ? "merges cleanly"
    : `conflicts with ${t} in ${s.conflictsTruncated ? `more than ${s.conflicts.length}` : plural(s.conflicts.length, "file")}`;
  const extra: string[] = [];
  if (s.blockers.includes("nothing_to_land")) extra.push(`it has nothing ${t} doesn't already have`);
  if (s.blockers.includes("protected_branch")) extra.push(`${t}'s protection rule requires a pull request or approvals, so it can't land yet`);
  if (s.blockers.includes("review_outdated")) extra.push("it was saved after the version its review shows, so the review has to be updated before it can land");
  if (s.blockers.includes("review_not_ready")) extra.push(`its review doesn't yet have what ${t}'s protection rule asks for (approvals, no requested changes, resolved threads)`);
  if (s.blockers.includes("checks_required")) extra.push(`${t}'s protection rule requires checks that haven't passed on this version`);
  const text = `${where}; ${merge}${extra.length ? `, but ${extra.join(", and ")}` : ""}.`;
  return text[0].toUpperCase() + text.slice(1);
}

const isStale = (e: unknown) => e instanceof ApiError && e.data.reason === "stale_head";
const noop = () => {};
const asyncNoop = async () => {};
const none = new Set<string>();

function ChangeDetail({ r, id }: { r: RepoInfo; id: string }) {
  const qc = useQueryClient();
  const key = ["changes", r.name, "change", id];
  const change = useQuery({
    queryKey: key,
    queryFn: () => changesApi.change(r.name, id),
    retry: (n, e) => !(e instanceof ApiError && e.status < 500) && n < 1,
  });
  const checks = useQuery({ queryKey: ["checks", "change", r.name, id, change.data?.head], queryFn: () => changesApi.checks(r.name, id), enabled: !!change.data });
  useLiveRefetch(
    () => Promise.all([change.refetch({ cancelRefetch: false }), checks.refetch({ cancelRefetch: false })]),
    { poll: CHANGE_POLL, gap: CHANGE_GAP },
  );
  const ch = change.data;
  const diff = useQuery({
    queryKey: ["changes", r.name, "diff", id, ch?.base, ch?.head],
    queryFn: () => loadDiff(r.name, id, ch!.head),
    enabled: !!ch,
    staleTime: Infinity,
    placeholderData: keepPreviousData,
    retry: (n, e) => !(e instanceof ApiError && e.status < 500) && n < 1,
  });
  useEffect(() => {
    if (!ch) return;
    document.title = `${ch.title} · ${r.name} · Unbottle`;
  }, [ch, r.name]);
  const lastDiff = useRef<DiffData | undefined>(undefined);
  if (diff.data) lastDiff.current = diff.data;
  const shownDiff = diff.data ?? lastDiff.current;
  const stale = isStale(diff.error);
  const refetchChange = change.refetch;
  useEffect(() => {
    if (stale) void refetchChange({ cancelRefetch: false });
  }, [stale, refetchChange]);
  if (change.isPending) return <span className="spinner" aria-label="Loading change" />;
  if (change.error && !ch) return <LoadError what="this change" error={change.error} retry={() => change.refetch()} busy={change.isFetching} />;
  if (!ch) return null;
  const write = r.permission === "write" || r.permission === "admin";
  const open = ch.state === "open";
  const onDone = async (next: Change) => {
    await qc.cancelQueries({ queryKey: key });
    qc.setQueryData(key, next);
    void qc.invalidateQueries({ queryKey: ["changes", r.name, "index"] });
  };
  const shownHead = shownDiff?.manifest.to ?? ch.head;
  const unseen = diff.error && !isStale(diff.error) && !diff.isFetching ? { head: ch.head, reason: diffFailure(diff.error) } : null;
  return (
    <article className="ch-page" aria-labelledby="change-title">
      <p className="small">
        <Link className="back-link" to="/repos/$name/changes" params={{ name: r.name }} search={ch.target === r.defaultBranch ? {} : { target: ch.target }} aria-label={`← Changes on ${ch.target}`}>
          <Icon name="arrow-left" size={13} />
          Changes on {ch.target}
        </Link>
      </p>
      <header className="ch-head">
        <div className="ch-head-line">
          <h2 id="change-title" className="ch-page-title">
            {ch.title}
          </h2>
        </div>
        <div className="ch-head-line">
          {ch.state === "open" && ch.status && <StatePill standing={standingOf(ch.status)} target={ch.target} />}
          {ch.state === "landed" && (
            <span className="ch-state ch-landed-state">
              <span className="ch-glyph" aria-hidden>
                <Icon name="check" size={12} strokeWidth={2} />
              </span>
              Landed
            </span>
          )}
          {ch.state === "abandoned" && <span className="ch-state ch-abandoned">Abandoned</span>}
          <span className="muted small">
            by <strong className="ch-by">{ch.owner.name}</strong> · into <code>{ch.target}</code> · {plural(ch.saves, "save")} · updated{" "}
            <time dateTime={ch.updatedAt} title={new Date(ch.updatedAt).toLocaleString()}>
              {ago(ch.updatedAt)}
            </time>{" "}
            · <code className="ch-id">{ch.id}</code>
          </span>
        </div>
        <WhereItStands r={r} ch={ch} />
        <ReviewLine r={r} ch={ch} shownHead={shownHead} diffShown={!!shownDiff} onDone={onDone} reload={() => void change.refetch({ cancelRefetch: false })} />
        {write && <Actions r={r} ch={ch} shownHead={shownHead} diffShown={!!shownDiff} unseen={unseen} onDone={onDone} reload={() => void change.refetch({ cancelRefetch: false })} />}
      </header>
      <section className="ch-section" aria-labelledby="ch-desc">
        <h3 id="ch-desc">Description</h3>
        {ch.description ? <div className="md ch-desc" dangerouslySetInnerHTML={{ __html: markdown(ch.description) }} /> : <p className="muted small">No description.</p>}
      </section>
      {open && ch.status && <Overlaps r={r} ch={ch} />}
      <section className="ch-section" aria-labelledby="ch-checks">
        <h3 id="ch-checks">Checks</h3>
        {checks.data && checks.data.head === ch.head ? <ChecksList checks={checks.data.view} unit="head" /> : checks.error ? <p className="warn small">Checks couldn't be loaded.</p> : <span className="spinner" aria-label="Loading checks" />}
      </section>
      <ChangeDiff
        r={r}
        ch={ch}
        diff={diff}
        shown={shownDiff}
        unseen={unseen}
        annotations={checks.data && checks.data.head === shownHead ? checks.data.view.filter((c) => !c.revisionsAgo).flatMap((c) => c.annotations ?? []) : []}
      />
    </article>
  );
}

function WhereItStands({ r, ch }: { r: RepoInfo; ch: Change }) {
  if (ch.state === "landed")
    return (
      <p className="ch-sentence" data-testid="standing">
        Landed on <code>{ch.target}</code> as{" "}
        <Link to="/repos/$name/history" params={{ name: r.name }} search={{ rev: ch.landedCommit }} className="sha">
          {short(ch.landedCommit)}
        </Link>{" "}
        {ch.closedAt && (
          <time dateTime={ch.closedAt} title={new Date(ch.closedAt).toLocaleString()}>
            {ago(ch.closedAt)}
          </time>
        )}
        .
      </p>
    );
  if (ch.state === "abandoned")
    return (
      <p className="ch-sentence" data-testid="standing">
        Abandoned{" "}
        {ch.closedAt && (
          <time dateTime={ch.closedAt} title={new Date(ch.closedAt).toLocaleString()}>
            {ago(ch.closedAt)}
          </time>
        )}
        . It can no longer land; its saves stay readable here.
      </p>
    );
  const s = ch.status;
  if (!s) return null;
  const conflicts = !s.mergeable && s.conflicts.length > 0 && (
    <ul className="ch-conflicts" aria-label="Conflicting paths">
      {s.conflicts.map((p) => (
        <li key={p}>
          <code>{p}</code>
        </li>
      ))}
    </ul>
  );
  const conflictsAndChecks = conflicts && s.blockers.includes("checks_required");
  return (
    <div className="ch-standing">
      <p className="ch-sentence" data-testid="standing">
        {standsSentence(ch)}
      </p>
      {conflictsAndChecks && (
        <div className="ch-conflict-group">
          <p className="small">
            Conflicts with {ch.target} in {s.conflictsTruncated ? "more than " : ""}
            {plural(s.conflicts.length, "file")}:
          </p>
          {conflicts}
        </div>
      )}
      <RequiredChecksList checks={s.requiredChecks} target={ch.target} />
      {!conflictsAndChecks && conflicts}
    </div>
  );
}

function ReportedStanding({ landable }: { landable: boolean }) {
  return (
    <p className="muted small">
      {landable
        ? "The last status read reported no blockers for this version; Unbottle checks again when you land."
        : "The last status read reported blockers for this version; Unbottle checks again when you land and refuses while any remain."}
    </p>
  );
}

function landRefusal(e: unknown, target: string) {
  if (!(e instanceof ApiError)) return `Couldn't land: ${(e as Error).message}`;
  const reason = e.data.reason as string | undefined;
  const conflicts = (e.data.conflicts as string[] | undefined) ?? [];
  const untouched = `${target} was not changed.`;
  switch (reason) {
    case "conflict":
      return `It conflicts with ${target} in ${conflicts.length ? conflicts.join(", ") : "some files"}; the agent has to sync it first. ${untouched}`;
    case "stale_head":
      return `It was saved again after you opened this. Review the new version, then land again. ${untouched}`;
    case "nothing_to_land":
      return `It has nothing ${target} doesn't already have. ${untouched}`;
    case "protected_branch":
      return `${target}'s protection rule requires a pull request or approvals. ${untouched}`;
    case "review_outdated":
      return `It was saved after the version its review shows; update the review first. ${untouched}`;
    case "review_not_ready":
      return `Its review isn't ready: ${refusedBlockers(e).join("; ")}. ${untouched}`;
    case "checks_required":
      return `${checksRefusal(e)} ${untouched}`;
    case "review_changed":
      return `Its review changed while it was landing. Check it, then land again. ${untouched}`;
    case "target_not_found":
      return `${target} doesn't exist any more.`;
    case "target_moving":
      return `${target} kept moving while it tried to land. Try again in a moment. ${untouched}`;
    case "busy":
      return `Too many lands are waiting for ${target}. Try again in a moment. ${untouched}`;
    case "landing":
      return "Someone else is landing it right now.";
    case "change_closed":
      return "It was closed meanwhile.";
  }
  return `Couldn't land: ${e.message}`;
}

function reviewRefusal(e: unknown, target: string) {
  if (!(e instanceof ApiError)) return (e as Error).message;
  switch (e.data.reason) {
    case "stale_head":
      return "It was saved again after you opened this; the page now shows the newer version. Look it over, then ask again.";
    case "nothing_to_review":
      return `It has nothing that differs from ${target} where it started, so there is nothing to review.`;
    case "change_closed":
      return "It was closed meanwhile.";
    case "landing":
      return "Someone is landing it right now.";
    case "not_owner":
      return "Only the change's owner can ask for its review.";
  }
  return e.message;
}

function ReviewLink({ review }: { review: ChangeReview }) {
  const pr = (
    <Link to="/prs/$id" params={{ id: String(review.pr) }}>
      pull request #{review.pr}
    </Link>
  );
  if (review.state === "open") return <>In review as {pr}.</>;
  if (review.state === "merged") return <>Reviewed in {pr}, merged when it landed.</>;
  return <>Its review, {pr}, was closed.</>;
}

function movedSince(review: ChangeReview) {
  return review.newerSaves > 0 ? `${plural(review.newerSaves, "save")} newer than the review.` : "Changed since the review.";
}

type ReviewLineProps = { r: RepoInfo; ch: Change; shownHead: string; diffShown: boolean; onDone: (c: Change) => Promise<void>; reload: () => void };

function ReviewLine({ r, ch, shownHead, diffShown, onDone, reload }: ReviewLineProps) {
  const ask = useMutation({
    mutationFn: () => changesApi.requestReview(r.name, ch.id, shownHead),
    onSuccess: async (a) => {
      await onDone({ ...a.change, status: a.change.status ?? ch.status });
      reload();
    },
    onError: (e) => isStale(e) && reload(),
  });
  const review = ch.review ?? null;
  const inReview = review?.state === "open";
  const owner = ch.isOwner && (r.permission === "write" || r.permission === "admin");
  const canAsk = owner && ch.state === "open" && (!inReview || review.moved);
  if (!review && !canAsk) return null;
  return (
    <div className="ch-review" aria-label="Review">
      <p className="ch-sentence">
        {review ? <ReviewLink review={review} /> : "Not up for review yet."}
        {inReview && review.moved && <span className="warn"> {movedSince(review)}</span>}
      </p>
      {canAsk && (
        <div className="row">
          <button
            type="button"
            className={inReview ? "primary" : ""}
            disabled={!diffShown || ask.isPending}
            title={diffShown ? undefined : "Available once the diff of what the review would show is on screen"}
            onClick={() => ask.mutate()}
          >
            {ask.isPending ? (inReview ? "Updating…" : "Requesting…") : inReview ? "Update review" : "Request review"}
          </button>
          <span className="muted small">
            {inReview ? "Shows" : "Asks for review of"} the version on screen, <code>{short(shownHead)}</code>.
          </span>
        </div>
      )}
      {ask.error && (
        <p className="field-error" role="alert">
          Not {inReview ? "updated" : "requested"}. {reviewRefusal(ask.error, ch.target)}
        </p>
      )}
    </div>
  );
}

type Unseen = { head: string; reason: string } | null;

function diffFailure(e: unknown) {
  if (e instanceof ApiError && e.data.reason === "too_large") return "it is larger than this page shows (32 MiB or 300,000 lines)";
  return e instanceof Error ? e.message : String(e);
}

type ActionsProps = { r: RepoInfo; ch: Change; shownHead: string; diffShown: boolean; unseen: Unseen; onDone: (c: Change) => Promise<void>; reload: () => void };

function Actions({ r, ch, shownHead, diffShown, unseen, onDone, reload }: ActionsProps) {
  const [panel, setPanel] = useState<"" | "land" | "abandon">("");
  const [landed, setLanded] = useState<LandAnswer | null>(null);
  const [seen, setSeen] = useState(shownHead);
  const [blind, setBlind] = useState<Unseen>(null);
  const [acknowledged, setAcknowledged] = useState(false);
  const land = useMutation({ mutationFn: () => changesApi.land(r.name, ch.id, seen), onSuccess: (a) => {
      setLanded(a);
      return onDone(a.change);
    },
    onError: (e) => e instanceof ApiError && e.data.requiredChecks !== undefined && reload(),
  });
  const abandon = useMutation({ mutationFn: () => changesApi.abandon(r.name, ch.id), onSuccess: onDone });
  const canAbandon = (ch.isOwner && r.permission !== "read") || r.permission === "admin";
  if (!landed && ch.state !== "open") return null;
  if (landed)
    return (
      <p className="ch-outcome good-text" role="status">
        Landed on <code>{ch.target}</code> as{" "}
        <Link to="/repos/$name/history" params={{ name: r.name }} search={{ rev: landed.commit }} className="sha">
          {short(landed.commit)}
        </Link>
        .
      </p>
    );
  return (
    <div className="ch-actions">
      {panel === "" && (
        <div className="row">
          <button
            type="button"
            disabled={!diffShown && !unseen}
            title={!diffShown && !unseen ? "Land is available once the diff of what it would land is on screen" : undefined}
            onClick={() => {
              setSeen(unseen ? unseen.head : shownHead);
              setBlind(unseen);
              setAcknowledged(false);
              land.reset();
              setPanel("land");
            }}
          >
            Land…
          </button>
          {canAbandon && (
            <button type="button" onClick={() => (abandon.reset(), setPanel("abandon"))}>
              Abandon…
            </button>
          )}
        </div>
      )}
      {panel === "land" && (
        <form
          className="inline-panel"
          aria-label="Land this change"
          onSubmit={(e) => {
            e.preventDefault();
            if (!blind || acknowledged) land.mutate();
          }}
          onKeyDown={(e) => e.key === "Escape" && setPanel("")}
        >
          <p>
            Land <strong>{ch.title}</strong> on <code>{ch.target}</code>? It becomes one commit on top of {ch.target}'s tip, at the version saved{" "}
            <code>{short(seen)}</code>.
          </p>
          {seen === ch.head && ch.status && <ReportedStanding landable={ch.status.landable} />}
          {seen === ch.head && ch.status?.requiredChecks?.some((c) => c.state !== "passed") && <RequiredChecksList checks={ch.status.requiredChecks} target={ch.target} />}
          {blind && (
            <div className="ch-blind" role="alert">
              <p>
                This page can't show the diff of <code>{short(blind.head)}</code>: {blind.reason}.{" "}
                {shownHead !== blind.head ? (
                  <>
                    The diff below is of <code>{short(shownHead)}</code>, an older version.
                  </>
                ) : (
                  "No diff of it is shown here."
                )}
              </p>
              <label className="check ch-ack">
                <input type="checkbox" checked={acknowledged} onChange={(e) => setAcknowledged(e.target.checked)} /> Land{" "}
                <code>{short(blind.head)}</code> without seeing its diff here
              </label>
            </div>
          )}
          <div className="row">
            <button autoFocus={!blind} disabled={land.isPending || (!!blind && !acknowledged)}>
              {land.isPending ? "Landing…" : `Land on ${ch.target}`}
            </button>
            <button type="button" className="link" onClick={() => setPanel("")}>
              {land.error ? "Close" : "Cancel"}
            </button>
          </div>
          {land.error && (
            <p className="field-error" role="alert">
              Not landed. {landRefusal(land.error, ch.target)}
            </p>
          )}
          {land.error && <RefusedChecks error={land.error} />}
        </form>
      )}
      {panel === "abandon" && (
        <form
          className="inline-panel"
          aria-label="Abandon this change"
          onSubmit={(e) => {
            e.preventDefault();
            abandon.mutate();
          }}
          onKeyDown={(e) => e.key === "Escape" && setPanel("")}
        >
          <p>
            Abandon <strong>{ch.title}</strong>? It can't land afterwards; its saves stay readable.
          </p>
          <div className="row">
            <button className="danger-btn" autoFocus disabled={abandon.isPending}>
              {abandon.isPending ? "Abandoning…" : "Abandon change"}
            </button>
            <button type="button" className="link" onClick={() => setPanel("")}>
              Cancel
            </button>
          </div>
          {abandon.error && (
            <p className="field-error" role="alert">
              Not abandoned: {abandon.error.message}
            </p>
          )}
        </form>
      )}
    </div>
  );
}

function Overlaps({ r, ch }: { r: RepoInfo; ch: Change }) {
  const s = ch.status!;
  return (
    <section className="ch-section" aria-labelledby="ch-overlaps">
      <h3 id="ch-overlaps">Overlaps</h3>
      {s.overlaps.length === 0 ? (
        <p className="muted small">No other open change on {ch.target} touches the same files.</p>
      ) : (
        <ul className="ch-overlap-list" aria-label="Changes touching the same files">
          {s.overlaps.map((o) => (
            <li key={o.change}>
              <Link to="/repos/$name/changes/$change" params={{ name: r.name, change: o.change }} className="ch-overlap-title">
                {o.title}
              </Link>
              <span className="muted small"> by {o.owner.name}</span>
              <div className="ch-shared">
                {o.paths.map((p) => (
                  <code key={p}>{p}</code>
                ))}
                {o.pathsTruncated && <span className="muted small">and more</span>}
              </div>
            </li>
          ))}
        </ul>
      )}
      {s.overlapsTruncated && <p className="muted small">Showing the first {s.overlaps.length} overlapping changes.</p>}
    </section>
  );
}

function diffHeight(m: DiffManifest) {
  const hunks = m.files.reduce((n, f) => n + Math.max(1, f.hunks.length), 0);
  return 48 + m.files.length * 36 + hunks * 28 + m.lines * 24;
}

type DiffData = Awaited<ReturnType<typeof loadDiff>>;

function ChangeDiff({
  r,
  ch,
  diff,
  shown,
  unseen,
  annotations,
}: {
  r: RepoInfo;
  ch: Change;
  diff: UseQueryResult<DiffData>;
  shown?: DiffData;
  unseen: Unseen;
  annotations: Annotation[];
}) {
  const manifest = shown?.manifest;
  const lazy = useLineLoader((ids) => changesApi.hunks(r.name, ch.id, ids, manifest!.to), `${ch.id}:${manifest?.to ?? ""}`);
  const lines = useMemo(() => {
    const pre = shown?.lines ?? new Map();
    if (lazy.lines.size === 0) return pre;
    return new Map([...pre, ...lazy.lines]);
  }, [shown, lazy.lines]);
  const sections = useMemo<Section[]>(
    () =>
      manifest
        ? [
            {
              key: "change",
              title: "",
              body: "",
              auto: true,
              hunks: manifest.files.flatMap((f) => (f.hunks.length ? f.hunks.map((h) => ({ file: f.path, hunkId: h.id })) : [{ file: f.path, hunkId: `file:${f.path}` }])),
            },
          ]
        : [],
    [manifest],
  );
  return (
    <section className="ch-section" aria-labelledby="ch-alters">
      <h3 id="ch-alters">What it alters</h3>
      {(diff.isPending || (isStale(diff.error) && !manifest)) && <span className="spinner" aria-label="Loading the diff" />}
      {unseen && (
        <div className="ch-diff-failed" role="alert">
          <p>
            The diff of the current version <code>{short(unseen.head)}</code> can't be shown here: {unseen.reason}.{" "}
            {manifest ? (
              <>
                The diff below is of an older version, <code>{short(manifest.to)}</code>.
              </>
            ) : null}
          </p>
          <button type="button" className="small" onClick={() => diff.refetch()} disabled={diff.isFetching}>
            Try again
          </button>
        </div>
      )}
      {manifest && manifest.files.length === 0 && <p className="muted small">It changes no files yet.</p>}
      {manifest && manifest.files.length > 0 && (
        <div className="ch-diff" aria-label="Diff" style={{ height: `min(75vh, ${diffHeight(manifest)}px)` }}>
          <DiffView
            prId={0}
            headSha={ch.head}
            baseSha={ch.base}
            manifest={manifest}
            sections={sections}
            lines={lines}
            requestLines={lazy.request}
            viewed={none}
            onViewed={noop}
            comments={[]}
            onComment={asyncNoop}
            onReply={asyncNoop}
            onResolve={noop}
            onDeletePending={noop}
            annotations={annotations}
            me={0}
            focus={null}
            onActiveSection={noop}
            canComment={false}
            readOnly
          />
        </div>
      )}
    </section>
  );
}
