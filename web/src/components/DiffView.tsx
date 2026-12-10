import { useVirtualizer, type Range, type Virtualizer } from "@tanstack/react-virtual";
import { flushSync } from "react-dom";
import { forwardRef, memo, useCallback, useEffect, useImperativeHandle, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { api, owns, type Annotation, type Comment, type DiffManifest, type FileDiff, type Hunk, type Line, type MoveRef, type Section } from "../lib/api";
import { useHighlight, type Token } from "../lib/highlight";
import { ago, sectionLabel, useEvent, useMediaQuery, useStoredFlag } from "../lib/util";
import { markdown } from "../lib/markdown";
import { annotationsAt, indexAnnotations } from "../lib/annotations";
import { useCommentActions, useCommentCtx } from "../lib/comments";
import { anchorOf, earlierByFile, rootOf, whereabouts, writtenOn } from "../lib/placement";
import { useThreadLink, useThreadLinked } from "../lib/threadLink";
import { Icon } from "./Icons";
import { SyncBadge } from "./SyncStatus";

// side "LEFT" makes line an old-file line number (a deleted line), as for comments.
export type Focus = { sectionKey?: string; filePath?: string; line?: number; side?: "LEFT" | "RIGHT"; hunkId?: string };

type Row =
  | { t: "section"; key: string; section: Section; index: number; total: number; viewed: number }
  | { t: "evidence"; key: string; sectionKey: string }
  | { t: "file"; key: string; file: FileDiff; part: number; sectionKey: string; hunkIds: string[]; collapsed: boolean }
  | { t: "hunk"; key: string; file: FileDiff; hunk: Hunk; sectionKey: string; viewed: boolean; collapsed: boolean }
  | { t: "lines"; key: string; file: FileDiff; hunk: Hunk; from: number; to: number; sectionKey: string }
  | { t: "ctx"; key: string; file: FileDiff; hunk: Hunk; start: number; texts: string[]; from: number; to: number; sectionKey: string }
  | { t: "thread"; key: string; file: FileDiff; hunk: Hunk; comments: Comment[]; sectionKey: string }
  | { t: "annotation"; key: string; file: FileDiff; hunk: Hunk; anns: Annotation[]; sectionKey: string }
  | { t: "composer"; key: string; file: FileDiff; hunk: Hunk; line: number; side: "LEFT" | "RIGHT"; sectionKey: string }
  | { t: "binary"; key: string; file: FileDiff; sectionKey: string };

export type DiffViewHandle = {
  focus: (f: Focus) => void;
  next: (kind: "hunk" | "section" | "file", dir: 1 | -1) => void;
  nextThread: (dir: 1 | -1) => boolean;
  toggleViewedCurrent: () => void;
  commentCurrent: () => void;
  toggleWrap: () => void;
  codeOnScreen: () => { sectionKey: string; filePath: string } | undefined;
};

type Props = {
  prId: number;
  headSha: string;
  baseSha: string;
  manifest: DiffManifest;
  sections: Section[];
  lines: Map<string, Line[]>;
  requestLines: (ids: string[]) => void;
  viewed: Set<string>;
  onViewed: (ids: string[], viewed: boolean) => void;
  comments: Comment[];
  onComment: (c: { body: string; filePath: string; line: number; side: "LEFT" | "RIGHT"; hunkId: string; pending: boolean }) => Promise<void>;
  onReply: (parentId: number, body: string) => Promise<void>;
  onResolve: (id: number, resolved: boolean) => void;
  onDeletePending: (id: number) => void;
  annotations: Annotation[];
  me: number;
  focus: Focus | null;
  onActiveSection: (key: string, filePath?: string) => void;
  editing?: { sectionOptions: { key: string; title: string }[]; assign: (hunkId: string, sectionKey: string) => void };
  canComment: boolean;
  readOnly?: boolean;
  toolbarStart?: ReactNode;
  toolbarEnd?: ReactNode;
  lead?: ReactNode;
  sectionEvidence?: ReadonlyMap<string, unknown>;
  renderSectionEvidence?: (sectionKey: string) => ReactNode;
  diffKey?: string;
  onReadingLead?: (reading: boolean) => void;
  onCodeOnScreen?: (visible: boolean) => void;
  onVisibleHunks?: (diffKey: string | undefined, hunkIds: string[]) => void;
};

// Fixed row heights, mirrored in styles.css (.line, .file-row, .hunk-row). Rows with these
// heights are positioned from the estimate alone, without a ResizeObserver per row.
const LINE_H = 20;
// Touch screens get taller code lines, so line numbers and comment buttons are 24 px targets (styles.css).
const LINE_H_COARSE = 24;
const FILE_H = 34;
const HUNK_H = 26;
const SPAN_OVERSCAN_LINES = 30;
const SPAN_STEP_LINES = 10;
const LOOKAHEAD_LINES = 430;

type FileRowT = Extract<Row, { t: "file" }>;
type CodeRow = Extract<Row, { t: "file" | "hunk" | "lines" | "ctx" | "binary" }>;
const isCodeRow = (r: Row): r is CodeRow => r.t === "file" || r.t === "hunk" || r.t === "lines" || r.t === "ctx" || r.t === "binary";
type HunkRowT = Extract<Row, { t: "hunk" }>;
type LinesRowT = Extract<Row, { t: "lines" }>;
type CtxRowT = Extract<Row, { t: "ctx" }>;
type ThreadRowT = Extract<Row, { t: "thread" }>;
type SpanRowT = LinesRowT | CtxRowT;
const isSpan = (r: Row): r is SpanRowT => r.t === "lines" || r.t === "ctx";
const spanKey = (kind: "l" | "c", hunkId: string, from: number, to: number) => (to - from === 1 ? `${kind}:${hunkId}:${from}` : `${kind}:${hunkId}:${from}-${to}`);
const spanLineKey = /^([lc]):(.+):(\d+)$/;
type ThreadMark = { roots: number[]; state: "open" | "resolved" | "pending" };
const threadRoots = (comments: Comment[]) => comments.filter((c) => !c.parentId || !comments.some((x) => x.id === c.parentId));
const lineRows = (r: Row) => (isSpan(r) ? r.to - r.from : 1);
const lineRowAt = (rows: Row[], target: number) => {
  for (let i = 0, at = 0; i < rows.length; at += lineRows(rows[i]), i++) if (target < at + lineRows(rows[i])) return { i, line: target - at };
  return null;
};

export const DiffView = forwardRef<DiffViewHandle, Props>(function DiffView(p, ref) {
  const parentRef = useRef<HTMLDivElement>(null);
  const [collapsedFiles, setCollapsedFiles] = useState<Set<string>>(() => new Set());
  const [expandedGenerated, setExpandedGenerated] = useState<Set<string>>(() => new Set());
  const [composer, setComposer] = useState<{ hunkId: string; line: number; side: "LEFT" | "RIGHT" } | null>(null);
  const [extraCtx, setExtraCtx] = useState<Map<string, { start: number; lines: string[] }>>(() => new Map());
  const [highlightLine, setHighlightLine] = useState<{ file: string; line: number; left?: boolean } | null>(null);
  const [showViewed, setShowViewed] = useState(false);
  const [announcement, setAnnouncement] = useState("");
  const [dimMoved, setDimMoved] = useState(true);
  const [wrap, setWrap] = useStoredFlag("unbottle.wrapLines", false);
  // Without wrapping, lines longer than the code column are cut off. Those lines get a
  // marker that opens just that line; the column width in characters comes from one hidden
  // probe line, so rows keep their fixed heights and nothing is measured per line.
  const [cols, setCols] = useState(0);
  const [openLines, setOpenLines] = useState<Set<string>>(() => new Set());
  const [lineFocus, setLineFocus] = useState<{ hunkId: string; line: number } | null>(null);
  const [shownDiff, setShownDiff] = useState(p.diffKey);
  if (shownDiff !== p.diffKey) {
    setShownDiff(p.diffKey);
    setCollapsedFiles(new Set());
    setExpandedGenerated(new Set());
    setComposer(null);
    setExtraCtx(new Map());
    setHighlightLine(null);
    setOpenLines(new Set());
    setLineFocus(null);
  }
  const currentDiff = useRef(p.diffKey);
  currentDiff.current = p.diffKey;
  useLayoutEffect(() => {
    parentRef.current?.scrollTo(0, 0);
  }, [p.diffKey]);
  const probeRef = useRef<HTMLDivElement>(null);
  const leadRef = useRef<HTMLDivElement>(null);
  const [leadHeight, setLeadHeight] = useState(0);
  const [roomAfterLastSection, setRoomAfterLastSection] = useState(0);
  useLayoutEffect(() => {
    const el = leadRef.current;
    if (!el) return setLeadHeight(0);
    const measure = () => setLeadHeight(el.offsetHeight);
    measure();
    const ro = new ResizeObserver(measure);
    ro.observe(el);
    return () => ro.disconnect();
  }, [!!p.lead]);
  useEffect(() => {
    const el = probeRef.current;
    if (!el) return;
    const measure = () => {
      const code = el.querySelector<HTMLElement>(".code");
      const ch = el.querySelector<HTMLElement>(".probe-ch");
      const w = ch ? ch.getBoundingClientRect().width / 10 : 0;
      if (code && w) setCols(Math.floor((code.clientWidth - 12) / w));
    };
    measure();
    const ro = new ResizeObserver(measure);
    ro.observe(el);
    document.fonts?.ready.then(measure);
    document.fonts?.addEventListener?.("loadingdone", measure);
    return () => {
      ro.disconnect();
      document.fonts?.removeEventListener?.("loadingdone", measure);
    };
  }, []);

  const files = useMemo(() => new Map(p.manifest.files.map((f) => [f.path, f])), [p.manifest]);
  const hasFiles = p.manifest.files.length > 0;
  const hunks = useMemo(() => {
    const m = new Map<string, { file: FileDiff; hunk: Hunk }>();
    for (const f of p.manifest.files) for (const h of f.hunks) m.set(h.id, { file: f, hunk: h });
    return m;
  }, [p.manifest]);

  const threads = useMemo(() => {
    const byHunkLine = new Map<string, Comment[]>();
    const byId = new Map(p.comments.map((c) => [c.id, c]));
    for (const c of p.comments) {
      const at = anchorOf(c, whereabouts(rootOf(c, byId), p.manifest), files, hunks);
      if (!at) continue;
      const k = `${at.hunkId}:${at.side}:${at.line}`;
      byHunkLine.set(k, [...(byHunkLine.get(k) ?? []), c]);
    }
    return byHunkLine;
  }, [p.comments, p.manifest, hunks, files]);
  const earlierCounts = useMemo(() => earlierByFile(p.comments, p.manifest), [p.comments, p.manifest]);

  const annsByLine = useMemo(() => indexAnnotations(p.annotations), [p.annotations]);
  const annotatedPaths = useMemo(() => new Set(p.annotations.map((a) => a.path)), [p.annotations]);
  const threadMarks = useMemo(() => {
    const byHunk = new Map<string, Map<string, ThreadMark>>();
    for (const [key, comments] of threads) {
      const at = key.lastIndexOf(":", key.lastIndexOf(":") - 1);
      const hid = key.slice(0, at);
      const roots = threadRoots(comments);
      const state = roots.some((c) => !c.resolved && !c.pending) ? "open" : roots.some((c) => c.pending) ? "pending" : "resolved";
      const marks = byHunk.get(hid) ?? new Map<string, ThreadMark>();
      byHunk.set(hid, marks.set(key.slice(at + 1), { roots: roots.map((c) => c.id), state }));
    }
    return byHunk;
  }, [threads]);
  const scanned = useRef(new Map<string, Line[]>());
  const placingBodies = useMemo(() => {
    const next = new Map<string, Line[]>();
    for (const [hid, body] of p.lines) {
      const file = hunks.get(hid)?.file;
      if (threadMarks.has(hid) || composer?.hunkId === hid || (file && (annotatedPaths.has(file.path) || (!!file.oldPath && annotatedPaths.has(file.oldPath))))) next.set(hid, body);
    }
    const prev = scanned.current;
    if (next.size === prev.size && [...next].every(([hid, body]) => prev.get(hid) === body)) return prev;
    scanned.current = next;
    return next;
  }, [p.lines, hunks, threadMarks, composer, annotatedPaths]);
  const ownRows = useMemo(() => {
    const m = new Map<string, Set<number>>();
    const own = (hid: string, line: number) => m.set(hid, (m.get(hid) ?? new Set()).add(line));
    for (const key of openLines) {
      const at = key.lastIndexOf(":");
      own(key.slice(2, at), Number(key.slice(at + 1)));
    }
    if (lineFocus) own(lineFocus.hunkId, lineFocus.line);
    return m;
  }, [openLines, lineFocus]);

  const rows = useMemo(() => {
    const out: Row[] = [];
    p.sections.forEach((s, si) => {
      const ids = s.hunks.map((h) => h.hunkId);
      if (!p.readOnly) out.push({ t: "section", key: `s:${s.key}`, section: s, index: si, total: p.sections.length, viewed: ids.filter((id) => p.viewed.has(id)).length });
      if (!p.readOnly && p.sectionEvidence?.has(s.key)) out.push({ t: "evidence", key: `e:${s.key}`, sectionKey: s.key });
      const parts = new Map<string, number>();
      let i = 0;
      while (i < s.hunks.length) {
        const path = s.hunks[i].file;
        const group: string[] = [];
        while (i < s.hunks.length && s.hunks[i].file === path) group.push(s.hunks[i++].hunkId);
        const f = files.get(path);
        if (!f) continue;
        const part = (parts.get(path) ?? 0) + 1;
        parts.set(path, part);
        const fk = `${s.key}:${path}:${part}`;
        const allViewed = group.every((id) => p.viewed.has(id));
        const collapsed =
          collapsedFiles.has(fk) !== ((f.generated && !expandedGenerated.has(fk)) || (allViewed && !showViewed && group.length > 0));
        out.push({ t: "file", key: `f:${fk}`, file: f, part, sectionKey: s.key, hunkIds: group, collapsed });
        if (collapsed) continue;
        if (f.binary || f.hunks.length === 0) {
          out.push({ t: "binary", key: `b:${fk}`, file: f, sectionKey: s.key });
          continue;
        }
        for (const hid of group) {
          const h = hunks.get(hid)?.hunk;
          if (!h) continue;
          const viewed = p.viewed.has(hid);
          const hCollapsed = viewed && !showViewed;
          out.push({ t: "hunk", key: `h:${hid}`, file: f, hunk: h, sectionKey: s.key, viewed, collapsed: hCollapsed });
          if (hCollapsed) continue;
          const extra = extraCtx.get(hid);
          if (extra) {
            const ctxRow = (from: number, to: number): Row => ({ t: "ctx", key: spanKey("c", hid, from, to), file: f, hunk: h, start: extra.start, texts: extra.lines, from, to, sectionKey: s.key });
            if (wrap) extra.lines.forEach((_, j) => out.push(ctxRow(j, j + 1)));
            else if (extra.lines.length) out.push(ctxRow(0, extra.lines.length));
          }
          const body = placingBodies.get(hid);
          const own = ownRows.get(hid);
          if (!wrap && !own && !body) {
            if (h.count) out.push({ t: "lines", key: spanKey("l", hid, 0, h.count), file: f, hunk: h, from: 0, to: h.count, sectionKey: s.key });
            continue;
          }
          const after = new Map<number, Row[]>();
          for (let li = 0; body && li < h.count; li++) {
            const l = body[li];
            if (!l) continue;
            const extras: Row[] = [];
            const anns = annotationsAt(annsByLine, f, l);
            if (anns) extras.push({ t: "annotation", key: `a:${hid}:${li}`, file: f, hunk: h, anns, sectionKey: s.key });
            for (const side of ["LEFT", "RIGHT"] as const) {
              const n = side === "LEFT" ? (l.k === "-" ? l.o : undefined) : l.n;
              if (!n) continue;
              const th = threads.get(`${hid}:${side}:${n}`);
              if (th) extras.push({ t: "thread", key: `t:${hid}:${side}:${n}`, file: f, hunk: h, comments: th, sectionKey: s.key });
              if (composer && p.canComment && composer.hunkId === hid && composer.line === n && composer.side === side)
                extras.push({ t: "composer", key: `m:${hid}`, file: f, hunk: h, line: n, side, sectionKey: s.key });
            }
            if (extras.length) after.set(li, extras);
          }
          let from = 0;
          const cut = (to: number) => {
            if (to > from) out.push({ t: "lines", key: spanKey("l", hid, from, to), file: f, hunk: h, from, to, sectionKey: s.key });
            from = to;
          };
          const breaks = wrap ? Array.from({ length: h.count }, (_, li) => li) : [...new Set([...after.keys(), ...(own ?? [])])].sort((a, b) => a - b);
          for (const li of breaks) {
            if (li >= h.count) break;
            if (wrap || own?.has(li)) cut(li);
            cut(li + 1);
            const extras = after.get(li);
            if (extras) out.push(...extras);
          }
          cut(h.count);
        }
      }
    });
    return out;
  }, [p.sections, p.sectionEvidence, p.viewed, placingBodies, p.readOnly, p.canComment, files, hunks, threads, annsByLine, ownRows, wrap, composer, collapsedFiles, expandedGenerated, extraCtx, showViewed]);

  const coarse = useMediaQuery("(pointer: coarse)");
  const lineH = coarse ? LINE_H_COARSE : LINE_H;
  const getItemKey = useCallback((i: number) => rows[i].key, [rows]);
  const virtualizer = useRef<Virtualizer<HTMLDivElement, Element> | null>(null);
  const [, setScrolled] = useState("");
  useEffect(() => {
    const el = parentRef.current;
    if (!el) return;
    const follow = () => flushSync(() => setScrolled(`${el.scrollTop}:${el.clientHeight}`));
    const ro = new ResizeObserver(follow);
    ro.observe(el);
    el.addEventListener("scroll", follow, { passive: true });
    return () => {
      ro.disconnect();
      el.removeEventListener("scroll", follow);
    };
  }, []);
  const drawnLines = useRef(new Map<number, [number, number]>());
  const rangeExtractor = (range: Range) => {
    const drawn = new Map<number, [number, number]>();
    drawnLines.current = drawn;
    const placed = virtualizer.current?.measurementsCache;
    const height = virtualizer.current?.scrollRect?.height ?? 0;
    const el = parentRef.current;
    if (!el || !height || placed?.length !== range.count || rows.length !== range.count) return [];
    const top = el.scrollTop;
    const bottom = top + height;
    const size = (i: number) => lineRows(rows[i]);
    const lineAt = (i: number, y: number, round: (n: number) => number) => (size(i) > 1 ? Math.min(size(i) - 1, Math.max(0, round((y - placed[i].start) / lineH))) : 0);
    let first = 0;
    for (let hi = range.count - 1; first < hi; ) {
      const mid = (first + hi + 1) >> 1;
      if (placed[mid].start <= top) first = mid;
      else hi = mid - 1;
    }
    let last = first;
    while (last < range.count - 1 && placed[last].end < bottom) last++;
    let from = lineAt(first, top, Math.floor) - SPAN_OVERSCAN_LINES;
    while (from < 0 && first > 0) from += size(--first);
    from = Math.max(0, from);
    let to = lineAt(last, bottom, (n) => Math.ceil(n) - 1) + SPAN_OVERSCAN_LINES + 1;
    while (to > size(last) && last < range.count - 1) to -= size(last++);
    to = Math.min(to, size(last));
    for (let i = first; i <= last; i++) {
      const r = rows[i];
      if (isSpan(r)) drawn.set(i, [r.from + (i === first ? from : 0), r.from + (i === last ? to : size(i))]);
    }
    return Array.from({ length: last - first + 1 }, (_, k) => first + k);
  };
  const v = useVirtualizer({
    count: rows.length,
    getScrollElement: () => parentRef.current,
    estimateSize: (i) => {
      const r = rows[i];
      if (isSpan(r)) return (r.to - r.from) * lineH;
      if (r.t === "file") return FILE_H;
      if (r.t === "hunk") return HUNK_H;
      if (r.t === "section") return r.section.body ? 110 : 64;
      if (r.t === "evidence") return 40;
      if (r.t === "thread") return 90 + r.comments.length * 70;
      if (r.t === "annotation") return 30 + r.anns.length * 40;
      if (r.t === "composer") return 130;
      return 36;
    },
    getItemKey,
    rangeExtractor,
    scrollMargin: leadHeight,
    paddingEnd: roomAfterLastSection,
  });
  virtualizer.current = v;

  // Wrapped lines have measured heights; drop them when going back to fixed-height lines,
  // and re-place every row when the line height changes with the pointer.
  useEffect(() => {
    v.measure();
  }, [wrap, lineH, v]);

  const items = v.getVirtualItems();
  const lastSectionIndex = useMemo(() => {
    for (let i = rows.length - 1; i >= 0; i--) if (rows[i].t === "section") return i;
    return -1;
  }, [rows]);
  const placedMeasurements = v.measurementsCache;
  const lastRowEnd = placedMeasurements.length ? placedMeasurements[placedMeasurements.length - 1].end : 0;
  const lastSectionStart = lastSectionIndex >= 0 && lastSectionIndex < placedMeasurements.length ? placedMeasurements[lastSectionIndex].start : 0;
  const scrollRectHeight = v.scrollRect?.height ?? 0;
  useLayoutEffect(() => {
    const lastSectionHeight = lastSectionIndex >= 0 && lastRowEnd > lastSectionStart ? lastRowEnd - lastSectionStart : 0;
    const room = lastSectionHeight ? Math.max(0, Math.round(scrollRectHeight - lastSectionHeight)) : 0;
    if (room !== roomAfterLastSection) setRoomAfterLastSection(room);
  }, [lastSectionIndex, lastRowEnd, lastSectionStart, scrollRectHeight, roomAfterLastSection]);
  const firstIndex = items[0]?.index ?? 0;
  const lastIndex = items[items.length - 1]?.index ?? -1;
  const offset = v.scrollOffset ?? 0;
  // The first row actually on screen (items include overscan above the viewport).
  const topIndex = (items.find((it) => it.end > offset + 1) ?? items[0])?.index ?? 0;
  const readingLead = leadHeight > 0 && offset < leadHeight;
  const reportReadingLead = useEvent((reading: boolean) => p.onReadingLead?.(reading));
  useEffect(() => {
    reportReadingLead(readingLead);
  }, [readingLead, reportReadingLead]);

  const viewHeight = v.scrollRect?.height || parentRef.current?.clientHeight || 0;
  // Load bodies for visible hunks plus the next few, so fast scrolling rarely shows placeholders.
  const { lines: loaded, requestLines } = p;
  const wantFrom = Math.floor(Math.max(0, offset - SPAN_OVERSCAN_LINES * lineH) / (lineH * SPAN_STEP_LINES));
  const wantTo = Math.ceil((offset + viewHeight + LOOKAHEAD_LINES * lineH) / (lineH * SPAN_STEP_LINES));
  useEffect(() => {
    if (lastIndex < 0) return;
    const want = new Set<string>();
    const top = wantFrom * lineH * SPAN_STEP_LINES;
    const bottom = wantTo * lineH * SPAN_STEP_LINES;
    for (let i = firstIndex; i < rows.length; i++) {
      const r = rows[i];
      const at = v.measurementsCache[i];
      if (at && at.start > bottom) break;
      if (at && at.end < top) continue;
      if ((r.t === "lines" || r.t === "hunk") && !loaded.has(r.hunk.id)) want.add(r.hunk.id);
    }
    if (want.size) requestLines([...want]);
  }, [firstIndex, lastIndex, wantFrom, wantTo, lineH, rows, loaded, requestLines, v]);

  const reportVisibleHunks = useEvent((key: string | undefined, ids: string[]) => p.onVisibleHunks?.(key, ids));
  const lastReportedVisible = useRef<{ key: string | undefined; ids: string[] } | null>(null);
  useEffect(() => {
    if (!p.onVisibleHunks || shownDiff !== p.diffKey || (p.manifest.files.length > 0 && p.sections.length === 0)) return;
    const seen = new Set<string>();
    const ids: string[] = [];
    if (lastIndex >= firstIndex && lastIndex >= 0) {
      for (let i = firstIndex; i <= lastIndex && i < rows.length; i++) {
        const r = rows[i];
        if ((r.t === "lines" || r.t === "hunk") && !seen.has(r.hunk.id)) {
          seen.add(r.hunk.id);
          ids.push(r.hunk.id);
        }
      }
    }
    // If uncollapsed hunks exist below a tall lead (or before first viewport measure),
    // still require the first uncollapsed hunk so actions wait for real lines to load.
    if (ids.length === 0) {
      for (let i = 0; i < rows.length; i++) {
        const r = rows[i];
        if (r.t === "lines" || r.t === "hunk") {
          ids.push(r.hunk.id);
          break;
        }
      }
    }
    const prev = lastReportedVisible.current;
    if (prev && prev.key === p.diffKey && prev.ids.length === ids.length && prev.ids.every((id, j) => id === ids[j])) return;
    lastReportedVisible.current = { key: p.diffKey, ids };
    reportVisibleHunks(p.diffKey, ids);
  }, [p.onVisibleHunks, p.diffKey, shownDiff, p.manifest.files.length, p.sections.length, firstIndex, lastIndex, rows, reportVisibleHunks]);

  // Where the reader is: the section and the file row that the top of the viewport belongs to.
  const { activeSection, fileIndex } = useMemo(() => {
    let section: string | undefined;
    let fileIndex = -1;
    for (let i = Math.min(topIndex, rows.length - 1); i >= 0; i--) {
      const r = rows[i];
      if (r.t === "section") {
        section = r.section.key;
        break;
      }
      if (r.t === "file") {
        fileIndex = i;
        section = r.sectionKey;
        break;
      }
    }
    return { activeSection: section, fileIndex };
  }, [topIndex, rows]);
  const fileRow = fileIndex >= 0 ? (rows[fileIndex] as FileRowT) : undefined;

  const anchor = useRef<{ keys: string[]; deltas: number[] } | null>(null);
  const anchoredManifest = useRef(p.manifest);
  useLayoutEffect(() => {
    if (!p.readOnly || anchoredManifest.current === p.manifest) return;
    anchoredManifest.current = p.manifest;
    const a = anchor.current;
    for (let k = 0; a && k < a.keys.length; k++) {
      const start = startOf(a.keys[k]);
      if (start === undefined) continue;
      v.scrollToOffset(start + a.deltas[k]);
      break;
    }
  }, [rows, p.readOnly, p.manifest, v]);
  useEffect(() => {
    const top = items.find((it) => it.end > offset + 1);
    const row = top && rows[top.index];
    const file = fileIndex >= 0 ? v.measurementsCache[fileIndex] : undefined;
    if (!top || !row) {
      anchor.current = null;
      return;
    }
    let key = row.key;
    let delta = offset - top.start;
    if (isSpan(row) && row.to - row.from > 1) {
      const li = Math.min(row.to - 1, row.from + Math.floor(delta / lineH));
      key = spanKey(row.t === "ctx" ? "c" : "l", row.hunk.id, li, li + 1);
      delta -= (li - row.from) * lineH;
    }
    anchor.current = { keys: [key, ...(file ? [rows[fileIndex].key] : [])], deltas: [delta, ...(file ? [offset - file.start] : [])] };
  });
  useEffect(() => {
    if (activeSection) p.onActiveSection(activeSection, fileRow?.file.path);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [activeSection, fileRow?.file.path]);

  // Keyboard navigation reads the live scroll position: a key pressed right after a jump
  // must not act on the offset from the previous render.
  const indexAt = (y: number) => v.getVirtualItemForOffset(y)?.index ?? 0;
  const liveOffset = () => parentRef.current?.scrollTop ?? offset;
  const liveLeadHeight = () => {
    const live = leadRef.current?.offsetHeight ?? 0;
    if (live !== leadHeight) flushSync(() => setLeadHeight(live));
    return live;
  };
  const currentHunkIndex = () => {
    for (let i = indexAt(liveOffset() + 80); i >= 0; i--) if (rows[i]?.t === "hunk") return i;
    return -1;
  };

  // Rows inside a file land below the sticky file header rather than under it.
  const scrollToIndex = (i: number) => {
    const r = rows[i];
    const under = r && r.t !== "file" && r.t !== "section";
    const at = v.getOffsetForIndex(i, "start");
    if (!at) return;
    v.scrollToOffset(Math.max(0, at[0] - (under ? FILE_H : 0)));
  };

  const startOf = (key: string) => {
    const line = spanLineKey.exec(key);
    for (let i = 0; i < rows.length; i++) {
      const r = rows[i];
      const at = v.measurementsCache[i];
      if (r.key === key) return at?.start;
      if (!line || !at || !isSpan(r) || r.t !== (line[1] === "l" ? "lines" : "ctx") || r.hunk.id !== line[2]) continue;
      const n = Number(line[3]);
      if (n >= r.from && n < r.to) return at.start + (n - r.from) * lineH;
    }
    return undefined;
  };

  useLayoutEffect(() => {
    if (!lineFocus) return;
    const i = rows.findIndex((r) => r.key === spanKey("l", lineFocus.hunkId, lineFocus.line, lineFocus.line + 1));
    if (i >= 0) v.scrollToIndex(i, { align: "center" });
  }, [lineFocus]);

  const pendingFocus = useRef<{ focus: Focus; hunkId: string } | null>(null);
  const doFocus = (f: Focus) => {
    pendingFocus.current = null;
    let idx = -1;
    let target: { hunkId: string; line: number } | null = null;
    if (f.filePath && f.line) {
      const left = f.side === "LEFT";
      idx = rows.findIndex((r) => {
        if (r.t !== "lines" || r.file.path !== f.filePath || (f.hunkId && r.hunk.id !== f.hunkId)) return false;
        const body = p.lines.get(r.hunk.id);
        for (let li = r.from; body && li < r.to; li++) {
          const l = body[li];
          if (left ? l?.k === "-" && l.o === f.line : l?.n === f.line) {
            target = { hunkId: r.hunk.id, line: li };
            return true;
          }
        }
        return false;
      });
      if (idx < 0) {
        // Line not loaded yet or outside the diff: fall back to the nearest hunk in that file.
        idx = rows.findIndex((r) => {
          if (r.t !== "hunk" || r.file.path !== f.filePath) return false;
          const [start, n] = left ? [r.hunk.oldStart, r.hunk.oldLines] : [r.hunk.newStart, r.hunk.newLines];
          return f.line! >= start - 3 && f.line! <= start + n + 3;
        });
        const h = idx >= 0 ? (rows[idx] as HunkRowT).hunk : undefined;
        if (h && !p.lines.has(h.id)) {
          pendingFocus.current = { focus: f, hunkId: h.id };
          p.requestLines([h.id]);
        }
      }
      setHighlightLine({ file: f.filePath, line: f.line, left });
    }
    if (idx < 0 && f.hunkId) idx = rows.findIndex((r) => r.t === "hunk" && r.hunk.id === f.hunkId);
    const fileRowIn = (sectionKey?: string) => rows.findIndex((r) => r.t === "file" && r.file.path === f.filePath && (!sectionKey || r.sectionKey === sectionKey));
    if (idx < 0 && f.filePath && !f.line && f.sectionKey) idx = fileRowIn(f.sectionKey);
    if (idx < 0 && f.filePath) idx = fileRowIn();
    if (idx < 0 && f.sectionKey) idx = rows.findIndex((r) => r.t === "section" && r.section.key === f.sectionKey);
    if (idx >= 0) {
      if (target) setLineFocus(target);
      else if (f.line) v.scrollToIndex(idx, { align: "center" });
      else scrollToIndex(idx);
    }
  };

  const jump = useEvent(doFocus);

  useEffect(() => {
    if (p.focus) doFocus(p.focus);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [p.focus]);

  useEffect(() => {
    const pf = pendingFocus.current;
    if (pf && p.lines.has(pf.hunkId)) {
      pendingFocus.current = null;
      jump(pf.focus);
    }
  }, [p.lines, jump]);

  const threadLink = useThreadLink();
  const pendingComment = useRef<string | null>(null);
  const revealComposer = useRef(false);
  const commentOnHunk = useEvent((hunkId: string) => {
    const body = p.lines.get(hunkId);
    if (!body) {
      pendingComment.current = hunkId;
      p.requestLines([hunkId]);
      return;
    }
    pendingComment.current = null;
    const l = body.find((x) => x.k !== " ") ?? body[0];
    if (!l) return;
    revealComposer.current = true;
    setComposer(l.k === "-" ? { hunkId, line: l.o!, side: "LEFT" } : { hunkId, line: l.n!, side: "RIGHT" });
  });
  const dialogOpen = () => Boolean(document.querySelector('[role="dialog"], dialog[open]') || parentRef.current?.closest("[inert]"));
  useEffect(() => {
    const hunkId = pendingComment.current;
    if (!hunkId || !p.lines.has(hunkId)) return;
    if (dialogOpen()) {
      pendingComment.current = null;
      return;
    }
    commentOnHunk(hunkId);
  }, [p.lines, commentOnHunk]);
  useLayoutEffect(() => {
    if (!composer || !revealComposer.current) return;
    revealComposer.current = false;
    if (dialogOpen()) return;
    const i = rows.findIndex((r) => r.t === "composer");
    const at = v.measurementsCache[i];
    const el = parentRef.current;
    if (!el || !at) return;
    if (at.start < el.scrollTop + FILE_H || at.end > el.scrollTop + el.clientHeight) v.scrollToIndex(i, { align: "center" });
    el.querySelector<HTMLTextAreaElement>(".vrow > .composer textarea")?.focus({ preventScroll: true });
  }, [composer]);

  useEffect(() => {
    pendingFocus.current = null;
    pendingComment.current = null;
  }, [p.diffKey]);

  useImperativeHandle(ref, () => ({
    focus: doFocus,
    next: (kind, dir) => {
      const lead = liveLeadHeight();
      const start = kind === "hunk" ? currentHunkIndex() : lead > 0 && liveOffset() < lead - 1 ? -1 : indexAt(liveOffset() + 1);
      for (let i = start + dir; i >= 0 && i < rows.length; i += dir) {
        const r = rows[i];
        if (r.t === kind) {
          scrollToIndex(i);
          if (r.t === "hunk") setAnnouncement(`Hunk in ${r.file.path}${r.hunk.header ? `, ${r.hunk.header}` : ""}`);
          else if (r.t === "file") setAnnouncement(`File ${r.file.path}`);
          else if (r.t === "section") setAnnouncement(`Section ${r.section.title}`);
          return;
        }
      }
      if (kind === "section" && dir < 0 && lead > 0) {
        v.scrollToOffset(0);
        setAnnouncement("Overview");
      }
    },
    nextThread: (dir) => {
      const lead = liveLeadHeight();
      const start = lead > 0 && liveOffset() < lead - 1 ? -1 : indexAt(liveOffset() + 1);
      const isOpenThread = (r: Row): r is ThreadRowT => r.t === "thread" && !r.comments.every((c) => c.resolved);
      const landOnThread = (i: number, r: ThreadRowT) => {
        v.scrollToIndex(i, { align: "center" });
        setAnnouncement(`Unresolved thread on ${r.file.path}`);
        const roots = threadRoots(r.comments);
        threadLink?.activate((roots.find((c) => !c.resolved) ?? roots[0]).id, "diff");
      };
      for (let i = start + dir; i >= 0 && i < rows.length; i += dir) {
        const r = rows[i];
        if (isOpenThread(r)) {
          landOnThread(i, r);
          return true;
        }
      }
      // Wrap around so repeated presses cycle through every unresolved thread in the diff.
      for (let i = dir > 0 ? 0 : rows.length - 1; i >= 0 && i < rows.length && i !== start; i += dir) {
        const r = rows[i];
        if (isOpenThread(r)) {
          landOnThread(i, r);
          return true;
        }
      }
      setAnnouncement("No unresolved threads in diff");
      return false;
    },
    codeOnScreen,
    toggleViewedCurrent: () => {
      const i = currentHunkIndex();
      if (i < 0) return;
      const r = rows[i] as HunkRowT;
      const nextViewed = !r.viewed;
      p.onViewed([r.hunk.id], nextViewed);
      setAnnouncement(`${nextViewed ? "Marked" : "Unmarked"} hunk in ${r.file.path} viewed`);
      if (!r.viewed) {
        const j = rows.findIndex((row, k) => k > i && row.t === "hunk");
        if (j < 0) return;
        const target = Math.max(0, lineRowsBefore(j) - (showViewed ? 0 : r.hunk.count));
        requestAnimationFrame(() => landOnLineRow(target));
      }
    },
    commentCurrent: () => {
      if (!p.canComment || p.readOnly || dialogOpen()) return;
      const lead = liveLeadHeight();
      const off = liveOffset();
      let found = -1;
      if (lead > 0 && off + 80 < lead) {
        const first = rows.findIndex((r) => r.t === "hunk");
        if (first >= 0 && v.measurementsCache[first] && v.measurementsCache[first].start <= off + viewHeight) found = first;
      } else {
        const at = indexAt(off + 80);
        for (let i = at; i >= 0; i--) {
          const row = rows[i];
          if (!row) continue;
          if (row.t === "hunk") {
            found = i;
            break;
          }
          if (row.t === "file" || row.t === "section" || row.t === "binary") break;
        }
        if (found < 0 && (rows[at]?.t === "file" || rows[at]?.t === "section")) {
          let filesLeft = rows[at]?.t === "section" ? 1 : 0;
          for (let i = at + 1; i < rows.length; i++) {
            const row = rows[i];
            if (!row) continue;
            const box = v.measurementsCache[i];
            if (box && box.start > off + viewHeight) break;
            if (row.t === "hunk") {
              found = i;
              break;
            }
            if (row.t === "file") {
              if (filesLeft <= 0) break;
              filesLeft--;
              continue;
            }
            if (row.t === "section" || row.t === "binary") break;
          }
        }
      }
      const r = rows[found];
      if (r?.t !== "hunk") setAnnouncement("No hunk on screen to comment on");
      else if (r.collapsed) setAnnouncement(`The hunk in ${r.file.path} is marked viewed, so its lines are hidden`);
      else commentOnHunk(r.hunk.id);
    },
    toggleWrap: () => hasFiles && setWrap(!wrap),
  }));

  const codeOnScreen = () => {
    const scroller = parentRef.current;
    if (!scroller) return undefined;
    const view = scroller.getBoundingClientRect();
    const pinned = scroller.parentElement?.querySelector(".sticky-file")?.getBoundingClientRect();
    const top = Math.max(view.top, pinned?.bottom ?? view.top);
    let first: { top: number; row: CodeRow } | undefined;
    for (const el of scroller.querySelectorAll<HTMLElement>(".vrow[data-index]")) {
      const row = rows[Number(el.dataset.index)];
      if (!row || !isCodeRow(row)) continue;
      for (const part of isSpan(row) ? el.querySelectorAll<HTMLElement>(".line") : [el]) {
        if (part.matches(".line.placeholder")) continue;
        const box = part.getBoundingClientRect();
        const shown = Math.min(box.bottom, view.bottom) - Math.max(box.top, top);
        if (shown < box.height / 2) continue;
        if (!first || box.top < first.top) first = { top: box.top, row };
      }
    }
    return first && { sectionKey: first.row.sectionKey, filePath: first.row.file.path };
  };
  const lineRowsBefore = (end: number) => rows.slice(0, end).reduce((n, r) => n + lineRows(r), 0);
  const landOnLineRow = useEvent((target: number) => {
    const at = lineRowAt(rows, target) ?? (rows.length ? { i: rows.length - 1, line: lineRows(rows[rows.length - 1]) - 1 } : null);
    const placed = at && v.measurementsCache[at.i];
    if (!at || !placed) return;
    const under = rows[at.i].t !== "file" && rows[at.i].t !== "section";
    v.scrollToOffset(Math.max(0, v.getOffsetForAlignment(placed.start + at.line * lineH, "start") - (under ? FILE_H : 0)));
  });

  const focusedControl = useRef<{ el: Element; line: string; control: string } | null>(null);
  const active = typeof document === "undefined" ? null : document.activeElement;
  const activeLine = active instanceof HTMLButtonElement && parentRef.current?.contains(active) ? active.closest<HTMLElement>("[data-line]")?.dataset.line : undefined;
  focusedControl.current = active && activeLine ? { el: active, line: activeLine, control: active.className } : null;
  useLayoutEffect(() => {
    const was = focusedControl.current;
    if (!was || was.el.isConnected) return;
    focusedControl.current = null;
    if (document.activeElement && document.activeElement !== document.body) return;
    const line = [...(parentRef.current?.querySelectorAll<HTMLElement>("[data-line]") ?? [])].find((l) => l.dataset.line === was.line);
    [...(line?.querySelectorAll<HTMLButtonElement>("button") ?? [])].find((b) => b.className === was.control)?.focus({ preventScroll: true });
  });
  const reportCodeOnScreen = useEvent(() => p.onCodeOnScreen?.(!!codeOnScreen()));
  useEffect(() => {
    if (!p.onCodeOnScreen) return;
    reportCodeOnScreen();
  }, [p.onCodeOnScreen, firstIndex, lastIndex, offset, rows, leadHeight, reportCodeOnScreen]);

  // Stable handlers for the memoized rows; they read the latest state when called.
  const onViewed = useEvent((ids: string[], val: boolean) => p.onViewed(ids, val));
  const commentAt = useEvent((hunkId: string, line: number, side: "LEFT" | "RIGHT") => {
    pendingComment.current = null;
    setComposer({ hunkId, line, side });
  });

  // When the diff gets shorter while a comment is being written (a phone rotating, a
  // foldable folding, a keyboard resizing the page), bring the comment box back into view.
  const keepComposerInView = useEvent(() => {
    const el = parentRef.current;
    const i = composer ? rows.findIndex((r) => r.t === "composer") : -1;
    const a = document.activeElement;
    if (!el || i < 0 || (a && a !== document.body && !a.closest(".composer"))) return;
    const box = el.querySelector(".composer")?.getBoundingClientRect();
    const view = el.getBoundingClientRect();
    if (!box || box.top < view.top + FILE_H || box.top + 40 > view.bottom) scrollToIndex(i);
  });
  useEffect(() => {
    const el = parentRef.current;
    if (!el) return;
    let h = el.clientHeight;
    const ro = new ResizeObserver(() => {
      if (el.clientHeight === h) return;
      h = el.clientHeight;
      keepComposerInView();
    });
    ro.observe(el);
    return () => ro.disconnect();
  }, [keepComposerInView]);
  const expandUp = useEvent(async (r: HunkRowT) => {
    const { file, hunk: h } = r;
    const cur = extraCtx.get(h.id);
    const end = (cur ? cur.start : h.newStart) - 1;
    if (end < 1) return;
    const start = Math.max(1, end - 19);
    const requestedFor = p.diffKey;
    const res = await api.context(p.prId, p.headSha, file.path, start, end);
    if (currentDiff.current !== requestedFor) return;
    setExtraCtx((m) => new Map(m).set(h.id, { start: res.start || start, lines: [...res.lines, ...(cur?.lines ?? [])] }));
  });
  const toggleFile = useEvent((r: FileRowT) => {
    const fk = r.key.slice(2);
    const flip = (s: Set<string>) => {
      const n = new Set(s);
      if (n.has(fk)) n.delete(fk);
      else n.add(fk);
      return n;
    };
    if (r.file.generated) setExpandedGenerated(flip);
    else setCollapsedFiles(flip);
  });

  const openLine = useEvent((key: string) => setOpenLines((s) => new Set(s).add(key)));
  const variable = (r: Row) => wrap || (r.t !== "lines" && r.t !== "ctx" && r.t !== "file" && r.t !== "hunk") || (r.t === "lines" && openLines.has(r.key));
  // Collapsing from the sticky header also brings the file's own row back into view.
  const toggleStickyFile = useEvent((r: FileRowT) => {
    toggleFile(r);
    requestAnimationFrame(() => scrollToIndex(fileIndex));
  });

  return (
    <>
      <div className="diff-toolbar">
        {p.toolbarStart}
        {hasFiles && (
          <span className="diff-stats">
            {p.manifest.files.length} files · <span className="add">+{p.manifest.adds.toLocaleString()}</span> <span className="del">−{p.manifest.dels.toLocaleString()}</span>
            <span className="lines"> · {p.manifest.lines.toLocaleString()} lines</span>
          </span>
        )}
        <span className="spacer" />
        {hasFiles && (
          <span className="diff-toggles">
            {!p.readOnly && (
              <label className="check">
                <input type="checkbox" checked={showViewed} onChange={(e) => setShowViewed(e.target.checked)} /> Show viewed
              </label>
            )}
            <label className="check move-toggle" title="De-emphasise code moved without changes, so real changes stand out">
              <input type="checkbox" checked={dimMoved} onChange={(e) => setDimMoved(e.target.checked)} /> Dim moved code
            </label>
            <label className="check" title="Wrap long lines instead of cutting them off (w)">
              <input type="checkbox" checked={wrap} onChange={(e) => setWrap(e.target.checked)} /> Wrap lines
            </label>
          </span>
        )}
        {p.toolbarEnd}
      </div>
      <div className="sr-only diff-live" aria-live="polite" aria-atomic="true">
        {announcement}
      </div>
      <div className="diff-viewport">
      {fileRow && fileIndex < topIndex && (
        <div className="sticky-file">
          <FileRow r={fileRow} viewed={fileRow.hunkIds.length > 0 && fileRow.hunkIds.every((id) => p.viewed.has(id))} onToggle={toggleStickyFile} onViewed={onViewed} readOnly={p.readOnly} earlier={earlierCounts.get(fileRow.file.path)} />
        </div>
      )}
      <div className={`diff-scroll ${dimMoved ? "dim-moved" : ""} ${wrap ? "wrap-lines" : ""} ${p.canComment ? "can-comment" : ""}`} ref={parentRef}>
        {p.lead && <div ref={leadRef}>{p.lead}</div>}
        <div style={{ height: v.getTotalSize(), position: "relative" }}>
          <div className="line-probe" ref={probeRef} aria-hidden>
            <span className="ln" />
            <span className="ln" />
            <span className="sign" />
            <span className="code">
              <span className="probe-ch" />
            </span>
          </div>
          {items.map((it) => {
            const r = rows[it.index];
            return (
              <div key={it.key} data-index={it.index} ref={variable(r) ? v.measureElement : undefined} className="vrow" style={{ transform: `translateY(${it.start - leadHeight}px)` }}>
                {r.t === "section" && <SectionRow r={r} />}
                {r.t === "evidence" && p.renderSectionEvidence?.(r.sectionKey)}
                {r.t === "file" && <FileRow r={r} viewed={r.hunkIds.length > 0 && r.hunkIds.every((id) => p.viewed.has(id))} onToggle={toggleFile} onViewed={onViewed} readOnly={p.readOnly} earlier={earlierCounts.get(r.file.path)} />}
                {r.t === "binary" && <div className="binary">{r.file.binary ? "Binary file" : r.file.status === "renamed" ? "Renamed without changes" : "No textual changes"}</div>}
                {r.t === "hunk" && <HunkRow r={r} onViewed={onViewed} onExpand={expandUp} editing={p.editing} readOnly={p.readOnly} />}
                {isSpan(r) && (
                  <Span r={r} drawn={drawnLines.current.get(it.index) ?? [r.from, Math.min(r.to, r.from + SPAN_OVERSCAN_LINES)]} lineH={lineH}>
                    {(i) =>
                      r.t === "ctx" ? (
                        <CtxLine key={i} r={r} j={i} />
                      ) : (
                        <LineRow
                          key={i}
                          hunkId={r.hunk.id}
                          path={r.file.path}
                          i={i}
                          lines={p.lines.get(r.hunk.id)}
                          moves={r.hunk.moves}
                          highlighted={highlightLine}
                          onJump={jump}
                          onComment={p.canComment ? commentAt : undefined}
                          cols={wrap ? 0 : cols}
                          open={openLines.has(spanKey("l", r.hunk.id, i, i + 1))}
                          onOpen={openLine}
                          rowKey={spanKey("l", r.hunk.id, i, i + 1)}
                          marks={threadMarks.get(r.hunk.id)}
                          coarse={coarse}
                        />
                      )
                    }
                  </Span>
                )}
                {r.t === "thread" && (
                  <Thread comments={r.comments} me={p.me} onResolve={p.onResolve} onReply={p.canComment ? p.onReply : undefined} onDeletePending={p.onDeletePending} />
                )}
                {r.t === "annotation" && <Annotations anns={r.anns} />}
                {r.t === "composer" && (
                  <Composer
                    draftKey={`line:${r.hunk.id}:${r.side}:${r.line}`}
                    review
                    suggestFrom={r.side === "RIGHT" ? p.lines.get(r.hunk.id)?.find((l) => l.n === r.line && l.k !== "-")?.t : undefined}
                    onCancel={() => setComposer(null)}
                    onSubmit={async (body, pending) => {
                      await p.onComment({ body, filePath: r.file.path, line: r.line, side: r.side, hunkId: r.hunk.id, pending });
                      setComposer(null);
                    }}
                  />
                )}
              </div>
            );
          })}
        </div>
      </div>
      </div>
    </>
  );
});

const SectionRow = memo(function SectionRow({ r }: { r: Extract<Row, { t: "section" }> }) {
  const total = r.section.hunks.length;
  return (
    <div className={`section-row ${r.section.auto ? "auto" : ""} ${total && r.viewed === total ? "done" : ""}`} id={`section-${r.section.key}`}>
      <div className="section-title">
        <span className="section-num">{r.index + 1}</span>
        <h2>{sectionLabel(r.section.title, r.index + 1)}</h2>
        <span className="muted">
          {r.viewed}/{total} viewed
        </span>
      </div>
      {r.section.body && <div className="section-body md" dangerouslySetInnerHTML={{ __html: markdown(r.section.body) }} />}
    </div>
  );
});

const FileRow = memo(function FileRow({
  r,
  viewed,
  onToggle,
  onViewed,
  readOnly,
  earlier,
}: {
  r: FileRowT;
  viewed: boolean;
  onToggle: (r: FileRowT) => void;
  onViewed: (ids: string[], v: boolean) => void;
  readOnly?: boolean;
  earlier?: number;
}) {
  const f = r.file;
  const base = f.path.lastIndexOf("/") + 1;
  return (
    <div className={`file-row ${viewed ? "viewed" : ""}`} onClick={() => onToggle(r)}>
      <button
        className="chev"
        aria-expanded={!r.collapsed}
        aria-label={`${r.collapsed ? "Expand" : "Collapse"} ${f.path}`}
        onClick={(e) => {
          e.stopPropagation();
          onToggle(r);
        }}
      >
        <Icon name="chevron-right" size={14} />
      </button>
      <span className={`file-status status-${f.status}`} title={f.status}>
        {f.status[0].toUpperCase()}
      </span>
      <span className="path" title={f.oldPath ? `${f.oldPath} → ${f.path}` : f.path}>
        {f.oldPath && (
          <>
            <span className="path-old">{f.oldPath}</span>
            <span className="muted"> → </span>
          </>
        )}
        {base > 0 && <span className="path-dir">{f.path.slice(0, base)}</span>}
        <span className="path-base">{f.path.slice(base)}</span>
        {r.part > 1 && <span className="muted"> (continued)</span>}
      </span>
      {f.generated && <span className="tag">generated</span>}
      {!!earlier && (
        <span className="muted small earlier-count">
          {earlier} comment{earlier === 1 ? "" : "s"} on earlier versions, in Conversation
        </span>
      )}
      <span className="add">+{f.adds}</span>
      <span className="del">−{f.dels}</span>
      {!readOnly && (
        <label className="check" onClick={(e) => e.stopPropagation()}>
          <input type="checkbox" checked={viewed} aria-description={`Mark ${f.path} viewed`} onChange={(e) => onViewed(r.hunkIds, e.target.checked)} /> Viewed
        </label>
      )}
    </div>
  );
});

const HunkRow = memo(function HunkRow({
  r,
  onViewed,
  onExpand,
  editing,
  readOnly,
}: {
  r: HunkRowT;
  onViewed: (ids: string[], v: boolean) => void;
  onExpand: (r: HunkRowT) => void;
  editing?: Props["editing"];
  readOnly?: boolean;
}) {
  const h = r.hunk;
  return (
    <div className={`hunk-row ${r.viewed ? "viewed" : ""}`}>
      {!readOnly && (
        <button className="link hunk-expand" title="Show 20 more lines above" aria-label="Show 20 more lines above" onClick={() => onExpand(r)}>
          <Icon name="unfold-vertical" size={14} />
        </button>
      )}
      <code>
        @@ −{h.oldStart},{h.oldLines} +{h.newStart},{h.newLines} @@
      </code>
      <span className="muted hunk-ctx">{h.header}</span>
      {editing && (
        <select value={r.sectionKey} onChange={(e) => editing.assign(h.id, e.target.value)} title="Move this hunk to a section">
          {editing.sectionOptions.map((o) => (
            <option key={o.key} value={o.key}>
              {o.title}
            </option>
          ))}
        </select>
      )}
      {!readOnly && (
        <label className="check">
          <input
            type="checkbox"
            checked={r.viewed}
            aria-description={`Mark hunk ${h.oldStart} to ${h.newStart} in ${r.file.path} viewed`}
            onChange={() => onViewed([h.id], !r.viewed)}
          />{" "}
          {r.collapsed ? `Viewed · ${h.count} lines hidden` : "Viewed"}
        </label>
      )}
    </div>
  );
});

function Span({ r, drawn, lineH, children }: { r: SpanRowT; drawn: [number, number]; lineH: number; children: (i: number) => ReactNode }) {
  const count = r.to - r.from;
  if (count === 1) return children(r.from);
  const shown: ReactNode[] = [];
  for (let i = drawn[0]; i < drawn[1]; i++) shown.push(children(i));
  return (
    <div style={{ height: count * lineH }}>
      {shown.length > 0 && <div style={{ transform: `translateY(${(drawn[0] - r.from) * lineH}px)` }}>{shown}</div>}
    </div>
  );
}

function CtxLine({ r, j }: { r: CtxRowT; j: number }) {
  const neu = r.start + j;
  return (
    <div className="line ctx extra">
      <span className="ln">{neu - (r.hunk.newStart - r.hunk.oldStart)}</span>
      <span className="ln">{neu}</span>
      <span className="sign"> </span>
      <span className="code">{r.texts[j]}</span>
    </div>
  );
}

const LineRow = memo(function LineRow({
  hunkId,
  path,
  i,
  lines,
  moves,
  highlighted,
  onComment,
  onJump,
  cols,
  open,
  onOpen,
  rowKey,
  marks,
  coarse,
}: {
  hunkId: string;
  path: string;
  i: number;
  lines?: Line[];
  moves?: MoveRef[];
  highlighted: { file: string; line: number; left?: boolean } | null;
  onComment?: (hunkId: string, line: number, side: "LEFT" | "RIGHT") => void;
  onJump: (f: Focus) => void;
  cols: number;
  open: boolean;
  onOpen: (rowKey: string) => void;
  rowKey: string;
  marks?: ReadonlyMap<string, ThreadMark>;
  coarse: boolean;
}) {
  const tokens = useHighlight(hunkId, path, lines);
  const l = lines?.[i];
  const side = l?.k === "-" ? "LEFT" : "RIGHT";
  const mark = l && marks?.get(`${side}:${l.k === "-" ? l.o : l.n}`);
  const linked = useThreadLinked(mark?.roots);
  if (!l) return <div className="line placeholder" />;
  const cls = l.k === "+" ? "add" : l.k === "-" ? "del" : "ctx";
  const hl =
    highlighted && highlighted.file === path && (highlighted.left ? l.k === "-" && l.o === highlighted.line : l.n === highlighted.line);
  const num = l.k === "-" ? l.o! : l.n!;
  const mv = l.m ? moves?.find((m) => m.id === l.m) : undefined;
  const moveCls = mv ? ` moved moved-${mv.dir} ${mv.exact ? "exact" : ""}` : "";
  const moveLink = mv && num === mv.start;
  const cut = !open && cols > 0 && l.t.length * 4 > cols && textCols(l.t) > cols - (moveLink ? 30 : 0) - (l.noeol ? 2 : 0);
  return (
    <div className={`line ${cls}${moveCls} ${hl ? "focus" : ""} ${open ? "open" : ""}${mark ? ` has-thread thread-${mark.state}` : ""}${linked ? " linked" : ""}`} data-line={rowKey}>
      <span className="ln" onClick={() => onComment?.(hunkId, num, side)}>
        {l.o ?? ""}
      </span>
      <span className="ln" onClick={() => onComment?.(hunkId, num, side)}>
        {l.n ?? ""}
        {onComment && (
          <button
            className="add-comment"
            aria-label={`Comment on ${side === "LEFT" ? "deleted " : ""}line ${num}`}
            onClick={(e) => {
              e.stopPropagation();
              onComment(hunkId, num, side);
            }}
          >
            <Icon name={coarse ? "message-square-plus" : "plus"} size={14} strokeWidth={2.25} />
          </button>
        )}
      </span>
      <span className="sign" title={mv ? (mv.dir === "to" ? "Moved away" : "Moved here") : undefined}>
        {mv ? (mv.dir === "to" ? "»" : "«") : l.k}
      </span>
      <span className="code">{tokens?.[i] ? <Tokens t={tokens[i]} /> : l.t}</span>
      {cut && (
        // Out of the tab order (a long diff would add one stop per cut-off line); keyboard
        // readers wrap every line with w. The full text is in the DOM either way.
        <button className="line-more" tabIndex={-1} aria-label={`Show all of line ${num}`} title="Show the whole line (w wraps all lines)" onClick={() => onOpen(rowKey)}>
          ⋯
        </button>
      )}
      {l.noeol && <span className="noeol" title="No newline at end of file"><Icon name="ban" size={12} /></span>}
      {moveLink && <MoveLink m={mv} onJump={onJump} />}
    </div>
  );
});

// Display width of a line, with tabs at the diff's tab-size of 4.
function textCols(t: string) {
  let n = 0;
  for (let i = 0; i < t.length; i++) n += t.charCodeAt(i) === 9 ? 4 - (n % 4) : 1;
  return n;
}

function MoveLink({ m, onJump }: { m: MoveRef; onJump: (f: Focus) => void }) {
  const kind = m.reindent ? " (reindented)" : m.exact ? "" : " (edited)";
  return (
    <button
      className={`move-link move-${m.dir}`}
      title={`Jump to the other side of this move, ${m.path}:${m.line}`}
      onClick={() => onJump({ filePath: m.path, line: m.line, side: m.dir === "to" ? "RIGHT" : "LEFT", hunkId: m.hunk })}
    >
      <Icon name="move-right" size={11} />
      <span className="move-target">
        {m.dir === "to" ? "Moved to" : "Moved from"} {m.path}:{m.line}
        {kind}
      </span>
    </button>
  );
}

function Tokens({ t }: { t: Token[] }) {
  return (
    <>
      {t.map((tok, j) => (
        <span key={j} style={tok.c ? { color: tok.c } : undefined}>
          {tok.t}
        </span>
      ))}
    </>
  );
}

function ThreadCard({ id, className, children }: { id: number; className: string; children: ReactNode }) {
  const link = useThreadLink();
  const linked = useThreadLinked(id);
  return (
    <div
      className={["thread", className, linked && "linked", linked === "active" && "active"].filter(Boolean).join(" ")}
      data-thread={id}
      onPointerEnter={() => link?.hover(id)}
      onPointerLeave={() => link?.hover(null)}
      onPointerDown={() => link?.activate(id, "diff")}
      onFocusCapture={() => link?.activate(id, "diff")}
    >
      {children}
    </div>
  );
}

function Thread({
  comments,
  me,
  onResolve,
  onReply,
  onDeletePending,
}: {
  comments: Comment[];
  me: number;
  onResolve: (id: number, r: boolean) => void;
  onReply?: (parentId: number, body: string) => Promise<void>;
  onDeletePending: (id: number) => void;
}) {
  const resolved = comments.every((c) => c.resolved);
  const [open, setOpen] = useState(!resolved);
  // A reply still being written reopens when the thread scrolls back into view.
  const drafts = useCommentCtx()?.drafts;
  const [replying, setReplying] = useState(() => comments.some((c) => drafts?.has(`reply:${c.id}`)));
  const roots = threadRoots(comments);
  if (!open)
    return (
      <ThreadCard id={roots[0].id} className="resolved collapsed">
        <button className="link" onClick={() => setOpen(true)}>
          <Icon name="check" size={13} />
          {comments.length} resolved comment{comments.length > 1 ? "s" : ""}
        </button>
      </ThreadCard>
    );
  return (
    <>
      {roots.map((root) => {
        const replies = comments.filter((c) => c.parentId === root.id);
        return (
          <ThreadCard key={root.id} id={root.id} className={root.resolved ? "resolved" : root.pending ? "pending" : ""}>
            {root.placement?.line !== undefined && <div className="muted small written-on">{writtenOn(root)}</div>}
            <CommentView c={root} onResolve={onResolve} me={me} onDeletePending={onDeletePending} />
            {replies.map((c) => (
              <div key={c.id} className="reply">
                <CommentView c={c} me={me} />
              </div>
            ))}
            {!root.pending && onReply && (
              <>
                {replying ? (
                  <Composer
                    draftKey={`reply:${root.id}`}
                    onCancel={() => setReplying(false)}
                    onSubmit={async (body) => {
                      await onReply(root.id, body);
                      setReplying(false);
                    }}
                  />
                ) : (
                  <button className="reply-box" onClick={() => setReplying(true)}>
                    Reply…
                  </button>
                )}
              </>
            )}
          </ThreadCard>
        );
      })}
    </>
  );
}

function Annotations({ anns }: { anns: Annotation[] }) {
  return (
    <div className="annotations">
      {anns.map((a, i) => (
        <div key={i} className={`annotation level-${a.level}`}>
          <Icon name={a.level === "failure" ? "circle-x" : a.level === "warning" ? "triangle-alert" : "info"} size={14} />
          <span>
            {a.title && <strong>{a.title}: </strong>}
            {a.message}
          </span>
        </div>
      ))}
    </div>
  );
}

export function CommentView({
  c,
  me,
  onResolve,
  onDeletePending,
}: {
  c: Comment;
  me?: number;
  onResolve?: (id: number, r: boolean) => void;
  onDeletePending?: (id: number) => void;
}) {
  const ctx = useCommentCtx();
  const { edit, del, apply } = useCommentActions();
  const [editing, setEditing] = useState<string | null>(null);
  const mine = owns(me ?? ctx?.me ?? 0, c.authorId);
  // Resolving: the thread's author, the PR's author, or anyone with write access (as the
  // server decides). onResolve is only passed for thread roots.
  const canResolve = !!onResolve && (mine || !!ctx?.isAuthor || !!ctx?.canResolveAny || !ctx);
  if (c.deleted)
    return (
      <div className="comment deleted" id={`comment-${c.id}`}>
        <span className="muted small">@{c.author}'s comment was deleted</span>
      </div>
    );
  return (
    <div className="comment" id={`comment-${c.id}`}>
      <div className="comment-head">
        <span className="avatar" data-initial={c.author.slice(0, 1).toUpperCase()} aria-hidden />
        <strong>@{c.author}</strong>
        <span className="muted">{ago(c.createdAt)}</span>
        {c.editedAt && <span className="muted small" title={`Edited ${ago(c.editedAt)}`}>(edited)</span>}
        {c.pending && <span className="tag pending-tag">Pending</span>}
        {c.githubUrl && (
          <a href={c.githubUrl} target="_blank" rel="noreferrer" className="muted comment-github" title="Synced with GitHub">
            GitHub
            <Icon name="arrow-up-right" size={12} />
          </a>
        )}
        {c.syncError && !c.sync?.job && (
          <span className="warn" title={c.syncError}>
            not synced
          </span>
        )}
        {ctx && <SyncBadge s={c.sync} prId={ctx.prId} mine={mine} />}
        <span className="spacer" />
        {mine && editing === null && (
          <button className="link comment-quiet" onClick={() => setEditing(c.body)}>
            Edit
          </button>
        )}
        {c.pending && mine && onDeletePending ? (
          <button className="link danger comment-quiet" onClick={() => onDeletePending(c.id)}>
            Delete
          </button>
        ) : (
          mine &&
          !c.pending && (
            <button className="link danger comment-quiet" onClick={() => confirm(c.githubId || c.sync ? "Delete this comment here and on GitHub?" : "Delete this comment?") && del.mutate(c.id)}>
              Delete
            </button>
          )
        )}
        {!c.pending && canResolve && (
          <button className="link" onClick={() => onResolve!(c.id, !c.resolved)}>
            <Icon name={c.resolved ? "rotate-ccw" : "check"} size={13} />
            {c.resolved ? "Unresolve" : "Resolve"}
          </button>
        )}
      </div>
      {editing !== null ? (
        <div className="composer inline">
          <textarea autoFocus aria-label="Edit comment" value={editing} onChange={(e) => setEditing(e.target.value)} onKeyDown={(e) => e.key === "Escape" && setEditing(null)} />
          <div className="row-end">
            <button onClick={() => setEditing(null)}>Cancel</button>
            <button
              className="primary"
              disabled={!editing.trim() || edit.isPending}
              onClick={() => edit.mutate({ id: c.id, body: editing }, { onSuccess: () => setEditing(null) })}
            >
              Save
            </button>
          </div>
          {edit.error && (
            <p className="field-error" role="alert">
              Couldn't save: {edit.error.message}
            </p>
          )}
        </div>
      ) : (
        <CommentBody c={c} />
      )}
      {del.error && del.variables === c.id && (
        <p className="field-error" role="alert">
          Couldn't delete: {del.error.message}
        </p>
      )}
      {(c.suggestions?.length ?? 0) > 0 && ctx && (
        <div className="suggestion-actions">
          {c.appliedSha ? (
            <span className="good-text small applied">
              <Icon name="check" size={13} />
              Applied in {c.appliedSha.slice(0, 7)}
            </span>
          ) : ctx.canApply ? (
            c.suggestions!.map((sg) => {
              const k = `${c.id}:${sg.index}`;
              return (
                <span key={k} className="row">
                  <button className="small primary" disabled={apply.isPending} onClick={() => apply.mutate([{ commentId: c.id, index: sg.index }])}>
                    Commit suggestion{c.suggestions!.length > 1 ? ` ${sg.index + 1}` : ""}
                  </button>
                  <label className="check">
                    <input type="checkbox" checked={ctx.batch.has(k)} onChange={() => ctx.toggleBatch(c.id, sg.index)} /> Add to batch
                  </label>
                </span>
              );
            })
          ) : (
            <span className="muted small">{ctx.applyHint}</span>
          )}
          {apply.error && (
            <span className="field-error" role="alert">
              Couldn't commit: {apply.error.message}
            </span>
          )}
        </div>
      )}
    </div>
  );
}

// Renders markdown, but shows ```suggestion blocks as the proposed replacement lines.
function CommentBody({ c }: { c: Comment }) {
  if (!c.suggestions?.length) return <div className="md" dangerouslySetInnerHTML={{ __html: markdown(c.body) }} />;
  const parts = c.body.split(/^[ \t]*```suggestion[ \t]*\n[\s\S]*?^[ \t]*```[ \t]*$/m);
  return (
    <div className="md">
      {parts.map((p, i) => (
        <div key={i}>
          {p.trim() && <div dangerouslySetInnerHTML={{ __html: markdown(p) }} />}
          {i < c.suggestions!.length && (
            <div className="suggestion">
              <div className="suggestion-head">
                <Icon name="diff" size={13} />
                <span>Suggested change{c.line ? ` to line ${c.line}` : ""}</span>
              </div>
              {(c.suggestions![i].text === "" ? [] : c.suggestions![i].text.split("\n")).map((l, j) => (
                <div key={j} className="line add">
                  <span className="sign">+</span>
                  <span className="code">{l}</span>
                </div>
              ))}
              {c.suggestions![i].text === "" && <div className="muted small suggestion-empty">Delete this line</div>}
            </div>
          )}
        </div>
      ))}
    </div>
  );
}

export function Composer({
  draftKey,
  onSubmit,
  onCancel,
  review,
  suggestFrom,
}: {
  draftKey: string;
  onSubmit: (body: string, pending: boolean) => Promise<void>;
  onCancel: () => void;
  review?: boolean;
  suggestFrom?: string; // current text of the line, to prefill a suggestion
}) {
  // Composers live in virtualized rows, which unmount when they leave the rendered window:
  // scrolling far, rotating a phone or folding a foldable must not throw away the text.
  const drafts = useCommentCtx()?.drafts;
  const [body, setBodyState] = useState(() => drafts?.get(draftKey) ?? "");
  const setBody = (next: string | ((b: string) => string)) =>
    setBodyState((b) => {
      const v = typeof next === "function" ? next(b) : next;
      if (v) drafts?.set(draftKey, v);
      else drafts?.delete(draftKey);
      return v;
    });
  const cancel = () => {
    drafts?.delete(draftKey);
    onCancel();
  };
  const ref = useRef<HTMLTextAreaElement>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const submit = async (pending: boolean) => {
    if (!body.trim() || busy) return;
    setBusy(true);
    setError("");
    try {
      await onSubmit(body, pending);
      // Only a send that succeeded discards the text; a failed one keeps it.
      drafts?.delete(draftKey);
    } catch (e) {
      // Keep the draft so nothing typed is lost.
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="composer">
      <textarea
        ref={ref}
        autoFocus={typeof document === "undefined" || !document.querySelector('[role="dialog"], dialog[open]')}
        value={body}
        aria-label={review ? "Comment" : "Reply"}
        placeholder={review ? "Comment (Markdown). ⌘/Ctrl+Enter adds to your review, Esc cancels." : "Reply (Markdown). ⌘/Ctrl+Enter to post."}
        onChange={(e) => setBody(e.target.value)}
        onKeyDown={(e) => {
          if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) submit(!!review);
          if (e.key === "Escape") cancel();
        }}
      />
      {error && (
        <p className="field-error" role="alert">
          Couldn't save the comment: {error}
        </p>
      )}
      <div className="row-end">
        {suggestFrom !== undefined && (
          <button
            className="link spacer-right"
            title="Propose replacement code the author can commit"
            onClick={() => {
              setBody((b) => `${b}${b && !b.endsWith("\n") ? "\n" : ""}\`\`\`suggestion\n${suggestFrom}\n\`\`\`\n`);
              ref.current?.focus();
            }}
          >
            <Icon name="diff" size={14} />
            Suggest change
          </button>
        )}
        <button onClick={cancel}>Cancel</button>
        {review && (
          <button disabled={busy || !body.trim()} onClick={() => submit(false)} title="Post immediately">
            Comment now
          </button>
        )}
        <button className="primary" disabled={busy || !body.trim()} onClick={() => submit(!!review)}>
          {review ? "Add to review" : "Reply"}
        </button>
      </div>
    </div>
  );
}
