import { useVirtualizer } from "@tanstack/react-virtual";
import { forwardRef, memo, useCallback, useEffect, useImperativeHandle, useMemo, useRef, useState } from "react";
import { api, type Annotation, type Comment, type DiffManifest, type FileDiff, type Hunk, type Line, type MoveRef, type Section } from "../lib/api";
import { useHighlight, type Token } from "../lib/highlight";
import { ago, markdown } from "../lib/util";
import { useCommentActions, useCommentCtx } from "../lib/comments";

// side "LEFT" makes line an old-file line number (a deleted line), as for comments.
export type Focus = { sectionKey?: string; filePath?: string; line?: number; side?: "LEFT" | "RIGHT"; hunkId?: string };

type Row =
  | { t: "section"; key: string; section: Section; index: number; total: number; viewed: number }
  | { t: "file"; key: string; file: FileDiff; part: number; sectionKey: string; hunkIds: string[]; collapsed: boolean }
  | { t: "hunk"; key: string; file: FileDiff; hunk: Hunk; sectionKey: string; viewed: boolean; collapsed: boolean }
  | { t: "line"; key: string; file: FileDiff; hunk: Hunk; i: number; sectionKey: string }
  | { t: "ctx"; key: string; file: FileDiff; hunk: Hunk; text: string; old: number; neu: number; sectionKey: string }
  | { t: "thread"; key: string; file: FileDiff; hunk: Hunk; comments: Comment[]; sectionKey: string }
  | { t: "annotation"; key: string; file: FileDiff; hunk: Hunk; anns: Annotation[]; sectionKey: string }
  | { t: "composer"; key: string; file: FileDiff; hunk: Hunk; line: number; side: "LEFT" | "RIGHT"; sectionKey: string }
  | { t: "binary"; key: string; file: FileDiff; sectionKey: string };

export type DiffViewHandle = {
  focus: (f: Focus) => void;
  next: (kind: "hunk" | "section", dir: 1 | -1) => void;
  toggleViewedCurrent: () => void;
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
  me: string;
  focus: Focus | null;
  onActiveSection: (key: string) => void;
  editing?: { sectionOptions: { key: string; title: string }[]; assign: (hunkId: string, sectionKey: string) => void };
  canComment: boolean;
};

const LINE_H = 20;

export const DiffView = forwardRef<DiffViewHandle, Props>(function DiffView(p, ref) {
  const parentRef = useRef<HTMLDivElement>(null);
  const [collapsedFiles, setCollapsedFiles] = useState<Set<string>>(() => new Set());
  const [expandedGenerated, setExpandedGenerated] = useState<Set<string>>(() => new Set());
  const [composer, setComposer] = useState<{ hunkId: string; line: number; side: "LEFT" | "RIGHT" } | null>(null);
  const [extraCtx, setExtraCtx] = useState<Map<string, { start: number; lines: string[] }>>(() => new Map());
  const [highlightLine, setHighlightLine] = useState<{ file: string; line: number; left?: boolean } | null>(null);
  const [showViewed, setShowViewed] = useState(false);
  const [dimMoved, setDimMoved] = useState(true);

  const files = useMemo(() => new Map(p.manifest.files.map((f) => [f.path, f])), [p.manifest]);
  const hunks = useMemo(() => {
    const m = new Map<string, { file: FileDiff; hunk: Hunk }>();
    for (const f of p.manifest.files) for (const h of f.hunks) m.set(h.id, { file: f, hunk: h });
    return m;
  }, [p.manifest]);

  // Threads attach to the hunk they were written on; GitHub-imported comments are matched by file+line.
  const threads = useMemo(() => {
    const byHunkLine = new Map<string, Comment[]>();
    // Replies inherit their root's anchor server-side, so they land in the same thread.
    for (const c of p.comments) {
      if (!c.filePath || !c.line) continue;
      let hid = c.hunkId && hunks.has(c.hunkId) ? c.hunkId : "";
      if (!hid) {
        const f = files.get(c.filePath);
        const h = f?.hunks.find((h) =>
          c.side === "LEFT"
            ? c.line! >= h.oldStart && c.line! < h.oldStart + Math.max(h.oldLines, 1)
            : c.line! >= h.newStart && c.line! < h.newStart + Math.max(h.newLines, 1),
        );
        if (!h) continue;
        hid = h.id;
      }
      const k = `${hid}:${c.side ?? "RIGHT"}:${c.line}`;
      byHunkLine.set(k, [...(byHunkLine.get(k) ?? []), c]);
    }
    return byHunkLine;
  }, [p.comments, hunks, files]);

  const annsByLine = useMemo(() => {
    const m = new Map<string, Annotation[]>();
    for (const a of p.annotations) {
      const k = `${a.path}:${a.endLine || a.startLine}`;
      m.set(k, [...(m.get(k) ?? []), a]);
    }
    return m;
  }, [p.annotations]);

  const rows = useMemo(() => {
    const out: Row[] = [];
    p.sections.forEach((s, si) => {
      const ids = s.hunks.map((h) => h.hunkId);
      out.push({ t: "section", key: `s:${s.key}`, section: s, index: si, total: p.sections.length, viewed: ids.filter((id) => p.viewed.has(id)).length });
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
            extra.lines.forEach((text, j) => {
              const neu = extra.start + j;
              out.push({ t: "ctx", key: `c:${hid}:${j}`, file: f, hunk: h, text, neu, old: neu - (h.newStart - h.oldStart), sectionKey: s.key });
            });
          }
          const body = p.lines.get(hid);
          for (let li = 0; li < h.count; li++) {
            out.push({ t: "line", key: `l:${hid}:${li}`, file: f, hunk: h, i: li, sectionKey: s.key });
            const l = body?.[li];
            if (!l) continue;
            if (l.n && l.k !== "-") {
              const anns = annsByLine.get(`${f.path}:${l.n}`);
              if (anns) out.push({ t: "annotation", key: `a:${hid}:${l.n}`, file: f, hunk: h, anns, sectionKey: s.key });
            }
            for (const side of ["LEFT", "RIGHT"] as const) {
              const n = side === "LEFT" ? (l.k === "-" ? l.o : undefined) : l.n;
              if (!n) continue;
              const th = threads.get(`${hid}:${side}:${n}`);
              if (th) out.push({ t: "thread", key: `t:${hid}:${side}:${n}`, file: f, hunk: h, comments: th, sectionKey: s.key });
              if (composer && composer.hunkId === hid && composer.line === n && composer.side === side)
                out.push({ t: "composer", key: `m:${hid}`, file: f, hunk: h, line: n, side, sectionKey: s.key });
            }
          }
        }
      }
    });
    return out;
  }, [p.sections, p.viewed, p.lines, files, hunks, threads, annsByLine, composer, collapsedFiles, expandedGenerated, extraCtx, showViewed]);

  const v = useVirtualizer({
    count: rows.length,
    getScrollElement: () => parentRef.current,
    estimateSize: (i) => {
      const r = rows[i];
      if (r.t === "line" || r.t === "ctx") return LINE_H;
      if (r.t === "section") return r.section.body ? 110 : 64;
      if (r.t === "thread") return 90 + r.comments.length * 70;
      if (r.t === "annotation") return 30 + r.anns.length * 40;
      if (r.t === "composer") return 130;
      return 36;
    },
    getItemKey: (i) => rows[i].key,
    overscan: 30,
  });

  const items = v.getVirtualItems();

  // Load bodies for visible hunks plus the next few, so fast scrolling rarely shows placeholders.
  useEffect(() => {
    if (!items.length) return;
    const want = new Set<string>();
    const last = Math.min(rows.length - 1, items[items.length - 1].index + 400);
    for (let i = items[0].index; i <= last; i++) {
      const r = rows[i];
      if ((r.t === "line" || r.t === "hunk") && !p.lines.has(r.hunk.id)) want.add(r.hunk.id);
    }
    if (want.size) p.requestLines([...want]);
  });

  const activeSection = useMemo(() => {
    const top = items.find((it) => it.end > v.scrollOffset! + 1) ?? items[0];
    if (!top) return undefined;
    for (let i = top.index; i >= 0; i--) {
      const r = rows[i];
      if (r.t === "section") return r.section.key;
      if ("sectionKey" in r) return r.sectionKey;
    }
    return undefined;
  }, [items, rows, v.scrollOffset]);
  useEffect(() => {
    if (activeSection) p.onActiveSection(activeSection);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [activeSection]);

  const currentHunkIndex = () => {
    const off = v.scrollOffset ?? 0;
    let best = -1;
    for (const it of items) {
      const r = rows[it.index];
      if (r.t === "hunk" && it.start <= off + 80) best = it.index;
    }
    if (best >= 0) return best;
    for (let i = items[0]?.index ?? 0; i >= 0; i--) if (rows[i].t === "hunk") return i;
    return -1;
  };

  const scrollToIndex = (i: number) => v.scrollToIndex(i, { align: "start", behavior: "auto" });

  const doFocus = (f: Focus) => {
    let idx = -1;
    if (f.filePath && f.line) {
      const left = f.side === "LEFT";
      idx = rows.findIndex((r) => {
        if (r.t !== "line" || r.file.path !== f.filePath || (f.hunkId && r.hunk.id !== f.hunkId)) return false;
        const l = p.lines.get(r.hunk.id)?.[r.i];
        return left ? l?.k === "-" && l.o === f.line : l?.n === f.line;
      });
      if (idx < 0) {
        // Line not loaded yet or outside the diff: fall back to the nearest hunk in that file.
        idx = rows.findIndex((r) => {
          if (r.t !== "hunk" || r.file.path !== f.filePath) return false;
          const [start, n] = left ? [r.hunk.oldStart, r.hunk.oldLines] : [r.hunk.newStart, r.hunk.newLines];
          return f.line! >= start - 3 && f.line! <= start + n + 3;
        });
        const h = idx >= 0 ? (rows[idx] as Extract<Row, { t: "hunk" }>).hunk : undefined;
        if (h) p.requestLines([h.id]);
      }
      setHighlightLine({ file: f.filePath, line: f.line, left });
    }
    if (idx < 0 && f.hunkId) idx = rows.findIndex((r) => r.t === "hunk" && r.hunk.id === f.hunkId);
    if (idx < 0 && f.filePath) idx = rows.findIndex((r) => r.t === "file" && r.file.path === f.filePath);
    if (idx < 0 && f.sectionKey) idx = rows.findIndex((r) => r.t === "section" && r.section.key === f.sectionKey);
    if (idx >= 0) v.scrollToIndex(idx, { align: f.line ? "center" : "start" });
  };

  const focusRef = useRef(doFocus);
  focusRef.current = doFocus;
  const jump = useCallback((f: Focus) => focusRef.current(f), []);

  useEffect(() => {
    if (p.focus) doFocus(p.focus);
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [p.focus]);

  useImperativeHandle(ref, () => ({
    focus: doFocus,
    next: (kind, dir) => {
      const cur = currentHunkIndex();
      const start = kind === "hunk" ? cur : items[0]?.index ?? 0;
      const want = kind === "hunk" ? "hunk" : "section";
      for (let i = start + dir; i >= 0 && i < rows.length; i += dir) {
        if (rows[i].t === want) {
          scrollToIndex(i);
          return;
        }
      }
    },
    toggleViewedCurrent: () => {
      const i = currentHunkIndex();
      if (i < 0) return;
      const r = rows[i] as Extract<Row, { t: "hunk" }>;
      p.onViewed([r.hunk.id], !r.viewed);
      if (!r.viewed) {
        for (let j = i + 1; j < rows.length; j++) {
          if (rows[j].t === "hunk") {
            requestAnimationFrame(() => scrollToIndex(Math.max(0, j - (showViewed ? 0 : r.hunk.count))));
            break;
          }
        }
      }
    },
  }));

  const expandUp = async (file: FileDiff, h: Hunk) => {
    const cur = extraCtx.get(h.id);
    const end = (cur ? cur.start : h.newStart) - 1;
    if (end < 1) return;
    const start = Math.max(1, end - 19);
    const res = await api.context(p.prId, p.headSha, file.path, start, end);
    setExtraCtx((m) => new Map(m).set(h.id, { start: res.start || start, lines: [...res.lines, ...(cur?.lines ?? [])] }));
  };

  const toggleFile = (r: Extract<Row, { t: "file" }>) => {
    const fk = r.key.slice(2);
    if (r.file.generated) {
      setExpandedGenerated((s) => {
        const n = new Set(s);
        n.has(fk) ? n.delete(fk) : n.add(fk);
        return n;
      });
      return;
    }
    setCollapsedFiles((s) => {
      const n = new Set(s);
      n.has(fk) ? n.delete(fk) : n.add(fk);
      return n;
    });
  };

  return (
    <div className={`diff-scroll ${dimMoved ? "dim-moved" : ""}`} ref={parentRef}>
      <div className="diff-toolbar">
        <span>
          {p.manifest.files.length} files · <span className="add">+{p.manifest.adds}</span> <span className="del">−{p.manifest.dels}</span> ·{" "}
          {p.manifest.lines.toLocaleString()} lines
        </span>
        <label className="check">
          <input type="checkbox" checked={showViewed} onChange={(e) => setShowViewed(e.target.checked)} /> Show viewed
        </label>
        <label className="check" title="De-emphasise code moved without changes, so real changes stand out">
          <input type="checkbox" checked={dimMoved} onChange={(e) => setDimMoved(e.target.checked)} /> Dim moved code
        </label>
      </div>
      <div style={{ height: v.getTotalSize(), position: "relative" }}>
        {items.map((it) => {
          const r = rows[it.index];
          return (
            <div key={it.key} data-index={it.index} ref={v.measureElement} className="vrow" style={{ transform: `translateY(${it.start}px)` }}>
              {r.t === "section" && <SectionRow r={r} />}
              {r.t === "file" && (
                <FileRow
                  r={r}
                  viewed={r.hunkIds.length > 0 && r.hunkIds.every((id) => p.viewed.has(id))}
                  onToggle={() => toggleFile(r)}
                  onViewed={(val) => p.onViewed(r.hunkIds, val)}
                />
              )}
              {r.t === "binary" && <div className="binary">{r.file.binary ? "Binary file" : r.file.status === "renamed" ? "Renamed without changes" : "No textual changes"}</div>}
              {r.t === "hunk" && (
                <HunkRow
                  r={r}
                  onViewed={() => p.onViewed([r.hunk.id], !r.viewed)}
                  onExpand={() => expandUp(r.file, r.hunk)}
                  editing={p.editing}
                />
              )}
              {r.t === "ctx" && <CtxLine r={r} />}
              {r.t === "line" && (
                <LineRow
                  hunkId={r.hunk.id}
                  path={r.file.path}
                  i={r.i}
                  lines={p.lines.get(r.hunk.id)}
                  moves={r.hunk.moves}
                  highlighted={highlightLine}
                  onJump={jump}
                  onComment={
                    p.canComment
                      ? (line, side) => setComposer({ hunkId: r.hunk.id, line, side })
                      : undefined
                  }
                />
              )}
              {r.t === "thread" && (
                <Thread comments={r.comments} me={p.me} onResolve={p.onResolve} onReply={p.canComment ? p.onReply : undefined} onDeletePending={p.onDeletePending} />
              )}
              {r.t === "annotation" && <Annotations anns={r.anns} />}
              {r.t === "composer" && (
                <Composer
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
  );
});

function SectionRow({ r }: { r: Extract<Row, { t: "section" }> }) {
  const total = r.section.hunks.length;
  return (
    <div className={`section-row ${r.section.auto ? "auto" : ""}`} id={`section-${r.section.key}`}>
      <div className="section-title">
        <span className="section-num">{r.index + 1}</span>
        <h2>{r.section.title}</h2>
        <span className="muted">
          {r.viewed}/{total} viewed
        </span>
      </div>
      {r.section.body && <div className="section-body md" dangerouslySetInnerHTML={{ __html: markdown(r.section.body) }} />}
    </div>
  );
}

function FileRow({ r, viewed, onToggle, onViewed }: { r: Extract<Row, { t: "file" }>; viewed: boolean; onToggle: () => void; onViewed: (v: boolean) => void }) {
  const f = r.file;
  return (
    <div className="file-row" onClick={onToggle}>
      <span className="chev">{r.collapsed ? "▸" : "▾"}</span>
      <span className={`status status-${f.status}`}>{f.status[0].toUpperCase()}</span>
      <span className="path">
        {f.oldPath && <span className="muted">{f.oldPath} → </span>}
        {f.path}
        {r.part > 1 && <span className="muted"> (continued)</span>}
      </span>
      {f.generated && <span className="tag">generated</span>}
      <span className="add">+{f.adds}</span>
      <span className="del">−{f.dels}</span>
      <label className="check" onClick={(e) => e.stopPropagation()}>
        <input type="checkbox" checked={viewed} onChange={(e) => onViewed(e.target.checked)} /> Viewed
      </label>
    </div>
  );
}

function HunkRow({
  r,
  onViewed,
  onExpand,
  editing,
}: {
  r: Extract<Row, { t: "hunk" }>;
  onViewed: () => void;
  onExpand: () => void;
  editing?: Props["editing"];
}) {
  const h = r.hunk;
  return (
    <div className={`hunk-row ${r.viewed ? "viewed" : ""}`}>
      <button className="link" title="Show 20 more lines above" onClick={onExpand}>
        ↥
      </button>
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
      <label className="check">
        <input type="checkbox" checked={r.viewed} onChange={onViewed} /> {r.collapsed ? `Viewed · ${h.count} lines hidden` : "Viewed"}
      </label>
    </div>
  );
}

function CtxLine({ r }: { r: Extract<Row, { t: "ctx" }> }) {
  return (
    <div className="line ctx extra">
      <span className="ln">{r.old}</span>
      <span className="ln">{r.neu}</span>
      <span className="sign"> </span>
      <span className="code">{r.text}</span>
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
}: {
  hunkId: string;
  path: string;
  i: number;
  lines?: Line[];
  moves?: MoveRef[];
  highlighted: { file: string; line: number; left?: boolean } | null;
  onComment?: (line: number, side: "LEFT" | "RIGHT") => void;
  onJump: (f: Focus) => void;
}) {
  const tokens = useHighlight(hunkId, path, lines);
  const l = lines?.[i];
  if (!l) return <div className="line placeholder" />;
  const cls = l.k === "+" ? "add" : l.k === "-" ? "del" : "ctx";
  const hl =
    highlighted && highlighted.file === path && (highlighted.left ? l.k === "-" && l.o === highlighted.line : l.n === highlighted.line);
  const side = l.k === "-" ? "LEFT" : "RIGHT";
  const num = l.k === "-" ? l.o! : l.n!;
  const mv = l.m ? moves?.find((m) => m.id === l.m) : undefined;
  const moveCls = mv ? ` moved moved-${mv.dir} ${mv.exact ? "exact" : ""}` : "";
  return (
    <div className={`line ${cls}${moveCls} ${hl ? "focus" : ""}`}>
      <span className="ln" onClick={() => onComment?.(num, side)}>
        {l.o ?? ""}
      </span>
      <span className="ln" onClick={() => onComment?.(num, side)}>
        {l.n ?? ""}
        {onComment && <span className="add-comment">+</span>}
      </span>
      <span className="sign" title={mv ? (mv.dir === "to" ? "Moved away" : "Moved here") : undefined}>
        {mv ? (mv.dir === "to" ? "»" : "«") : l.k}
      </span>
      <span className="code">{tokens?.[i] ? <Tokens t={tokens[i]} /> : l.t}</span>
      {l.noeol && <span className="noeol" title="No newline at end of file">⊘</span>}
      {mv && num === mv.start && <MoveLink m={mv} onJump={onJump} />}
    </div>
  );
});

function MoveLink({ m, onJump }: { m: MoveRef; onJump: (f: Focus) => void }) {
  const kind = m.reindent ? " (reindented)" : m.exact ? "" : " (edited)";
  return (
    <button
      className="move-link"
      title="Jump to the other side of this move"
      // Counterpart lines are new-file lines for "to" moves and old-file (deleted) lines for "from" moves.
      onClick={() => onJump({ filePath: m.path, line: m.line, side: m.dir === "to" ? "RIGHT" : "LEFT", hunkId: m.hunk })}
    >
      {m.dir === "to" ? "Moved to" : "Moved from"} {m.path}:{m.line}
      {kind}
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

function Thread({
  comments,
  me,
  onResolve,
  onReply,
  onDeletePending,
}: {
  comments: Comment[];
  me: string;
  onResolve: (id: number, r: boolean) => void;
  onReply?: (parentId: number, body: string) => Promise<void>;
  onDeletePending: (id: number) => void;
}) {
  const resolved = comments.every((c) => c.resolved);
  const [open, setOpen] = useState(!resolved);
  const [replying, setReplying] = useState(false);
  // A line can host several threads (e.g. one imported from GitHub, one from Unbottle).
  const roots = comments.filter((c) => !c.parentId || !comments.some((x) => x.id === c.parentId));
  if (!open)
    return (
      <div className="thread resolved">
        <button className="link" onClick={() => setOpen(true)}>
          {comments.length} resolved comment{comments.length > 1 ? "s" : ""}
        </button>
      </div>
    );
  return (
    <>
      {roots.map((root) => {
        const replies = comments.filter((c) => c.parentId === root.id);
        return (
          <div key={root.id} className={`thread ${root.resolved ? "resolved" : ""} ${root.pending ? "pending" : ""}`}>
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
          </div>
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
          <strong>{a.level === "failure" ? "✕" : a.level === "warning" ? "!" : "i"}</strong>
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
  me?: string;
  onResolve?: (id: number, r: boolean) => void;
  onDeletePending?: (id: number) => void;
}) {
  const ctx = useCommentCtx();
  const { edit, del, apply } = useCommentActions();
  const [editing, setEditing] = useState<string | null>(null);
  const viewer = me ?? ctx?.me ?? "";
  const mine = !!viewer && c.author.toLowerCase() === viewer.toLowerCase();
  if (c.deleted)
    return (
      <div className="comment deleted" id={`comment-${c.id}`}>
        <span className="muted small">@{c.author}'s comment was deleted</span>
      </div>
    );
  return (
    <div className="comment" id={`comment-${c.id}`}>
      <div className="comment-head">
        <strong>@{c.author}</strong>
        <span className="muted">{ago(c.createdAt)}</span>
        {c.editedAt && <span className="muted small" title={`Edited ${ago(c.editedAt)}`}>(edited)</span>}
        {c.pending && <span className="tag pending-tag">Pending</span>}
        {c.githubUrl && (
          <a href={c.githubUrl} target="_blank" rel="noreferrer" className="muted" title="Synced with GitHub">
            GitHub ↗
          </a>
        )}
        {c.syncError && (
          <span className="warn" title={c.syncError}>
            not synced
          </span>
        )}
        <span className="spacer" />
        {mine && editing === null && (
          <button className="link" onClick={() => setEditing(c.body)}>
            Edit
          </button>
        )}
        {c.pending && mine && onDeletePending ? (
          <button className="link danger" onClick={() => onDeletePending(c.id)}>
            Delete
          </button>
        ) : (
          mine &&
          !c.pending && (
            <button className="link danger" onClick={() => confirm("Delete this comment here and on GitHub?") && del.mutate(c.id)}>
              Delete
            </button>
          )
        )}
        {!c.pending && onResolve && (
          <button className="link" onClick={() => onResolve(c.id, !c.resolved)}>
            {c.resolved ? "Unresolve" : "Resolve"}
          </button>
        )}
      </div>
      {editing !== null ? (
        <div className="composer inline">
          <textarea autoFocus value={editing} onChange={(e) => setEditing(e.target.value)} />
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
          {edit.error && <p className="warn small">{edit.error.message}</p>}
        </div>
      ) : (
        <CommentBody c={c} />
      )}
      {(c.suggestions?.length ?? 0) > 0 && ctx && (
        <div className="suggestion-actions">
          {c.appliedSha ? (
            <span className="good-text small">✓ Applied in {c.appliedSha.slice(0, 7)}</span>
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
            <span className="muted small">The PR author can commit this suggestion.</span>
          )}
          {apply.error && <span className="warn small">{apply.error.message}</span>}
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
              <div className="suggestion-head">Suggested change{c.line ? ` to line ${c.line}` : ""}</div>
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

function Composer({
  onSubmit,
  onCancel,
  review,
  suggestFrom,
}: {
  onSubmit: (body: string, pending: boolean) => Promise<void>;
  onCancel: () => void;
  review?: boolean;
  suggestFrom?: string; // current text of the line, to prefill a suggestion
}) {
  const [body, setBody] = useState("");
  const ref = useRef<HTMLTextAreaElement>(null);
  const [busy, setBusy] = useState(false);
  const submit = async (pending: boolean) => {
    if (!body.trim()) return;
    setBusy(true);
    try {
      await onSubmit(body, pending);
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="composer">
      <textarea
        ref={ref}
        autoFocus
        value={body}
        placeholder={review ? "Comment (Markdown). ⌘/Ctrl+Enter adds to your review, Esc cancels." : "Reply (Markdown). ⌘/Ctrl+Enter to post."}
        onChange={(e) => setBody(e.target.value)}
        onKeyDown={(e) => {
          if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) submit(!!review);
          if (e.key === "Escape") onCancel();
        }}
      />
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
            ± Suggest change
          </button>
        )}
        <button onClick={onCancel}>Cancel</button>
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
