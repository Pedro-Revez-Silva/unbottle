import { annotationsOnSide, type AnnotationIndex } from "./annotations";
import type { Annotation, Comment, DiffManifest, FileDiff, Hunk, Line, Section } from "./api";
import { pairOf, type SplitPair } from "./splitDiff";

export const LINE_H = 22;
export const LINE_H_COARSE = 26;
export const FILE_H = 44;
export const HUNK_H = 30;
export const FILE_END_H = 20;
export const DOCK_H = 48;

export type Side = "LEFT" | "RIGHT";

export type Row =
  | { t: "section"; key: string; section: Section; index: number; total: number; viewed: number }
  | { t: "evidence"; key: string; sectionKey: string }
  | { t: "file"; key: string; file: FileDiff; part: number; sectionKey: string; hunkIds: string[]; collapsed: boolean }
  | { t: "hunk"; key: string; file: FileDiff; hunk: Hunk; sectionKey: string; viewed: boolean; collapsed: boolean }
  | { t: "lines"; key: string; file: FileDiff; hunk: Hunk; from: number; to: number; pairs?: readonly SplitPair[]; sectionKey: string }
  | { t: "ctx"; key: string; file: FileDiff; hunk: Hunk; start: number; texts: string[]; from: number; to: number; sectionKey: string }
  | { t: "thread"; key: string; file: FileDiff; hunk: Hunk; comments: Comment[]; side: Side; sectionKey: string }
  | { t: "annotation"; key: string; file: FileDiff; hunk: Hunk; anns: Annotation[]; side: Side; sectionKey: string }
  | { t: "composer"; key: string; file: FileDiff; hunk: Hunk; line: number; side: Side; sectionKey: string }
  | { t: "binary"; key: string; file: FileDiff; sectionKey: string }
  | { t: "file-end"; key: string; file: FileDiff; sectionKey: string; collapsed: boolean };

export type RowOf<T extends Row["t"]> = Extract<Row, { t: T }>;
export type SpanRowT = RowOf<"lines" | "ctx">;
export type CodeRow = RowOf<"file" | "hunk" | "lines" | "ctx" | "binary">;

const IN_CARD: ReadonlySet<Row["t"]> = new Set(["hunk", "lines", "ctx", "thread", "annotation", "composer", "binary"]);
const FIXED: ReadonlySet<Row["t"]> = new Set(["lines", "ctx", "file", "hunk", "file-end"]);

export const isSpan = (r: Row): r is SpanRowT => r.t === "lines" || r.t === "ctx";
export const isCodeRow = (r: Row): r is CodeRow => r.t === "file" || r.t === "hunk" || r.t === "lines" || r.t === "ctx" || r.t === "binary";
export const isInCard = (r: Row) => IN_CARD.has(r.t);
export const isFixed = (r: Row) => FIXED.has(r.t);

export const spanKey = (kind: "l" | "c" | "p", hunkId: string, from: number, to: number) => (to - from === 1 ? `${kind}:${hunkId}:${from}` : `${kind}:${hunkId}:${from}-${to}`);
export const spanLineKey = /^([lc]):(.+):(\d+)$/;

export const threadRoots = (comments: Comment[]) => comments.filter((c) => !c.parentId || !comments.some((x) => x.id === c.parentId));

export const lineRows = (r: Row) => (isSpan(r) ? r.to - r.from : 1);

export const lineIndexes = (r: RowOf<"lines">): number[] => {
  if (!r.pairs) return Array.from({ length: r.to - r.from }, (_, j) => r.from + j);
  return r.pairs.slice(r.from, r.to).flatMap(({ left, right }) => (left && right && left.index !== right.index ? [left.index, right.index] : [(left ?? right)!.index]));
};

export const lineOffset = (r: SpanRowT, index: number) => {
  const at = r.t === "lines" && r.pairs ? pairOf(r.pairs, index) : index;
  return at >= r.from && at < r.to ? at - r.from : -1;
};

export const lineIndexAt = (r: SpanRowT, offset: number) => {
  const at = Math.min(r.to - 1, r.from + offset);
  if (r.t === "ctx" || !r.pairs) return at;
  const pair = r.pairs[at];
  return (pair.left ?? pair.right)!.index;
};

export const lineRowAt = (rows: Row[], target: number) => {
  for (let i = 0, at = 0; i < rows.length; at += lineRows(rows[i]), i++) if (target < at + lineRows(rows[i])) return { i, line: target - at };
  return null;
};

export function estimateRow(r: Row, lineH: number) {
  if (isSpan(r)) return (r.to - r.from) * lineH;
  if (r.t === "file") return FILE_H;
  if (r.t === "hunk") return HUNK_H;
  if (r.t === "file-end") return FILE_END_H;
  if (r.t === "section") return r.section.body ? 190 : 120;
  if (r.t === "evidence") return 72;
  if (r.t === "thread") return 110 + r.comments.length * 76;
  if (r.t === "annotation") return 34 + r.anns.length * 44;
  if (r.t === "composer") return 150;
  return 40;
}

export const estimateDiffHeight = (m: DiffManifest, lineH = LINE_H_COARSE) =>
  64 + m.files.reduce((n, f) => n + FILE_H + FILE_END_H + Math.max(1, f.hunks.length) * HUNK_H, 0) + m.lines * lineH;

export type RowInput = {
  sections: Section[];
  files: ReadonlyMap<string, FileDiff>;
  hunks: ReadonlyMap<string, { file: FileDiff; hunk: Hunk }>;
  viewed: ReadonlySet<string>;
  sectionEvidence?: ReadonlyMap<string, unknown>;
  readOnly: boolean;
  canComment: boolean;
  showViewed: boolean;
  wrap: boolean;
  collapsedFiles: ReadonlySet<string>;
  expandedGenerated: ReadonlySet<string>;
  revealedHunks?: ReadonlySet<string>;
  extraCtx: ReadonlyMap<string, { start: number; lines: string[] }>;
  bodies: ReadonlyMap<string, Line[]>;
  pairs?: ReadonlyMap<string, readonly SplitPair[]>;
  ownRows: ReadonlyMap<string, ReadonlySet<number>>;
  threads: ReadonlyMap<string, Comment[]>;
  annotations: AnnotationIndex;
  composer: { hunkId: string; line: number; side: Side } | null;
};

export function buildRows(p: RowInput): Row[] {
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
      const f = p.files.get(path);
      if (!f) continue;
      const part = (parts.get(path) ?? 0) + 1;
      parts.set(path, part);
      const fk = `${s.key}:${path}:${part}`;
      const allViewed = group.every((id) => p.viewed.has(id) && !p.revealedHunks?.has(id));
      const collapsed = p.collapsedFiles.has(fk) !== ((!!f.generated && !p.expandedGenerated.has(fk)) || (allViewed && !p.showViewed && group.length > 0));
      const end: Row = { t: "file-end", key: `x:${fk}`, file: f, sectionKey: s.key, collapsed };
      out.push({ t: "file", key: `f:${fk}`, file: f, part, sectionKey: s.key, hunkIds: group, collapsed });
      if (!collapsed) {
        if (f.binary || f.hunks.length === 0) out.push({ t: "binary", key: `b:${fk}`, file: f, sectionKey: s.key });
        else
          for (const hid of group) {
            const h = p.hunks.get(hid)?.hunk;
            if (h) pushHunk(out, p, f, h, s.key);
          }
      }
      out.push(end);
    }
  });
  return out;
}

function pushHunk(out: Row[], p: RowInput, f: FileDiff, h: Hunk, sectionKey: string) {
  const hid = h.id;
  const viewed = p.viewed.has(hid);
  const collapsed = viewed && !p.showViewed && !p.revealedHunks?.has(hid);
  out.push({ t: "hunk", key: `h:${hid}`, file: f, hunk: h, sectionKey, viewed, collapsed });
  if (collapsed) return;
  const extra = p.extraCtx.get(hid);
  if (extra) {
    const ctxRow = (from: number, to: number): Row => ({ t: "ctx", key: spanKey("c", hid, from, to), file: f, hunk: h, start: extra.start, texts: extra.lines, from, to, sectionKey });
    if (p.wrap) extra.lines.forEach((_, j) => out.push(ctxRow(j, j + 1)));
    else if (extra.lines.length) out.push(ctxRow(0, extra.lines.length));
  }
  const body = p.bodies.get(hid);
  const pairs = p.pairs?.get(hid);
  const count = pairs ? pairs.length : h.count;
  const linesRow = (from: number, to: number): Row => ({ t: "lines", key: spanKey(pairs ? "p" : "l", hid, from, to), file: f, hunk: h, from, to, ...(pairs && { pairs }), sectionKey });
  if (!p.wrap && !p.ownRows.has(hid) && !body) {
    if (count) out.push(linesRow(0, count));
    return;
  }
  const { own, after } = placeByRow(p.ownRows.get(hid), extrasByLine(p, f, h, body, sectionKey), pairs);
  let from = 0;
  const cut = (to: number) => {
    if (to > from) out.push(linesRow(from, to));
    from = to;
  };
  const breaks = p.wrap ? Array.from({ length: count }, (_, li) => li) : [...new Set([...after.keys(), ...(own ?? [])])].sort((a, b) => a - b);
  for (const li of breaks) {
    if (li >= count) break;
    if (p.wrap || own?.has(li)) cut(li);
    cut(li + 1);
    const extras = after.get(li);
    if (extras) out.push(...extras);
  }
  cut(count);
}

function placeByRow(own: ReadonlySet<number> | undefined, after: Map<number, Row[]>, pairs: readonly SplitPair[] | undefined) {
  if (!pairs || (!own && !after.size)) return { own, after };
  const rowOf = new Map<number, number>();
  pairs.forEach(({ left, right }, at) => {
    if (left) rowOf.set(left.index, at);
    if (right) rowOf.set(right.index, at);
  });
  const paired = new Map<number, Row[]>();
  for (const [li, extras] of after) {
    const at = rowOf.get(li);
    if (at !== undefined) paired.set(at, [...(paired.get(at) ?? []), ...extras]);
  }
  return { own: own && new Set([...own].flatMap((li) => rowOf.get(li) ?? [])), after: paired };
}

function extrasByLine(p: RowInput, f: FileDiff, h: Hunk, body: Line[] | undefined, sectionKey: string) {
  const hid = h.id;
  const after = new Map<number, Row[]>();
  for (let li = 0; body && li < h.count; li++) {
    const l = body[li];
    if (!l) continue;
    const extras: Row[] = [];
    for (const side of ["LEFT", "RIGHT"] as const) {
      const anns = annotationsOnSide(p.annotations, f, l, side);
      if (anns) extras.push({ t: "annotation", key: `a:${hid}:${li}:${side}`, file: f, hunk: h, anns, side, sectionKey });
    }
    for (const side of ["LEFT", "RIGHT"] as const) {
      const n = side === "LEFT" ? (l.k === "+" ? undefined : l.o) : l.n;
      if (!n) continue;
      const th = p.threads.get(`${hid}:${side}:${n}`);
      if (th) extras.push({ t: "thread", key: `t:${hid}:${side}:${n}`, file: f, hunk: h, comments: th, side, sectionKey });
      if (p.composer && p.canComment && p.composer.hunkId === hid && p.composer.line === n && p.composer.side === side) extras.push({ t: "composer", key: `m:${hid}`, file: f, hunk: h, line: n, side, sectionKey });
    }
    if (extras.length) after.set(li, extras);
  }
  return after;
}
