import { expect, test } from "bun:test";
import { indexAnnotations } from "../src/lib/annotations";
import type { Annotation, Comment, DiffManifest, FileDiff, Hunk, Line, Section } from "../src/lib/api";
import { FILE_END_H, FILE_H, HUNK_H, LINE_H, LINE_H_COARSE, buildRows, estimateDiffHeight, estimateRow, lineRowAt, lineRows, type Row, type RowInput } from "../src/lib/diffRows";

function rng(seed: number) {
  let s = seed >>> 0;
  return () => {
    s = (s + 0x6d2b79f5) >>> 0;
    let t = Math.imul(s ^ (s >>> 15), 1 | s);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

function generate(seed: number) {
  const next = rng(seed);
  const int = (n: number) => Math.floor(next() * n);
  const files: FileDiff[] = Array.from({ length: 1 + int(6) }, (_, fi) => {
    const binary = int(5) === 0;
    const hunks: Hunk[] = binary
      ? []
      : Array.from({ length: int(4) }, (_, hi) => {
          const count = int(40);
          return { id: `h${fi}-${hi}`, oldStart: hi * 100 + 1, oldLines: 0, newStart: hi * 100 + 1, newLines: count, header: "", adds: count, dels: 0, count };
        });
    return { path: `src/f${fi}.ts`, status: "modified", binary, generated: int(5) === 0, adds: 0, dels: 0, hunks };
  });
  const refs = files.flatMap((f) => (f.hunks.length ? f.hunks.map((h) => ({ file: f.path, hunkId: h.id })) : [{ file: f.path, hunkId: `file:${f.path}` }]));
  const sections: Section[] = Array.from({ length: 1 + int(3) }, (_, si) => ({ key: `s${si}`, title: `Section ${si}`, body: int(2) ? "Body" : "", auto: false, hunks: [] }));
  for (const ref of refs) sections[int(sections.length)].hunks.push(ref);
  sections.push({ key: "stray", title: "Stray", body: "", auto: true, hunks: [{ file: "not/in/the/diff.ts", hunkId: "gone" }] });
  const ids = refs.map((r) => r.hunkId);
  const some = (share: number) => new Set(ids.filter(() => next() < share));
  const bodies = new Map<string, Line[]>();
  for (const f of files) for (const h of f.hunks) if (int(2)) bodies.set(h.id, Array.from({ length: h.count }, (_, li) => ({ k: "+", n: h.newStart + li, t: `line ${li}` })));
  const manifest: DiffManifest = { from: "a", to: "b", adds: 0, dels: 0, lines: files.reduce((n, f) => n + f.hunks.reduce((m, h) => m + h.count, 0), 0), files };
  const parts = sections.flatMap((s) => files.flatMap((f) => [1, 2].map((part) => `${s.key}:${f.path}:${part}`)));
  const input: RowInput = {
    sections,
    files: new Map(files.map((f) => [f.path, f])),
    hunks: new Map(files.flatMap((f) => f.hunks.map((h) => [h.id, { file: f, hunk: h }] as const))),
    viewed: some(0.4),
    readOnly: int(6) === 0,
    canComment: true,
    showViewed: int(2) === 0,
    wrap: int(3) === 0,
    collapsedFiles: new Set(parts.filter(() => next() < 0.2)),
    expandedGenerated: new Set(parts.filter(() => next() < 0.5)),
    extraCtx: new Map(),
    bodies,
    ownRows: new Map(),
    threads: new Map(),
    annotations: new Map(),
    composer: null,
  };
  return { manifest, input };
}

const SEEDS = Array.from({ length: 200 }, (_, i) => i + 1);
const total = (rows: Row[]) => rows.reduce((n, r) => n + lineRows(r), 0);

test("every file card is opened by one file row and closed by one file-end row", () => {
  const seen = { collapsed: 0, expanded: 0, binary: 0, viewedHidden: 0 };
  for (const seed of SEEDS) {
    const { input } = generate(seed);
    let open: Extract<Row, { t: "file" }> | null = null;
    for (const r of buildRows(input)) {
      if (r.t === "section" || r.t === "evidence") expect(open, `seed ${seed}`).toBeNull();
      else if (r.t === "file") {
        expect(open, `seed ${seed}`).toBeNull();
        open = r;
        seen[r.collapsed ? "collapsed" : "expanded"]++;
        if (r.collapsed && r.hunkIds.every((id) => input.viewed.has(id))) seen.viewedHidden++;
      } else if (r.t === "file-end") {
        expect(open?.file.path, `seed ${seed}`).toBe(r.file.path);
        expect(open?.sectionKey).toBe(r.sectionKey);
        expect(open?.collapsed).toBe(r.collapsed);
        expect(`x${open?.key.slice(1)}`).toBe(r.key);
        open = null;
      } else {
        expect(open?.collapsed, `seed ${seed}`).toBe(false);
        expect(open?.file.path).toBe(r.file.path);
        if (r.t === "binary") seen.binary++;
      }
    }
    expect(open, `seed ${seed}`).toBeNull();
  }
  for (const n of Object.values(seen)) expect(n).toBeGreaterThan(0);
});

test("row keys are unique", () => {
  for (const seed of SEEDS) {
    const keys = buildRows(generate(seed).input).map((r) => r.key);
    expect(new Set(keys).size, `seed ${seed}`).toBe(keys.length);
  }
});

test("the line rows drawn are exactly the lines of the hunks that are not collapsed, wrapped or not", () => {
  for (const seed of SEEDS) {
    const { input } = generate(seed);
    for (const wrap of [false, true]) {
      const rows = buildRows({ ...input, wrap });
      const shown = rows.reduce((n, r) => n + (r.t === "hunk" && !r.collapsed ? r.hunk.count : 0), 0);
      const drawn = rows.reduce((n, r) => n + (r.t === "lines" ? r.to - r.from : 0), 0);
      expect(drawn, `seed ${seed}, wrap ${wrap}`).toBe(shown);
    }
  }
});

test("closing a card costs one row per file part and changes no other count", () => {
  for (const seed of SEEDS) {
    const rows = buildRows(generate(seed).input);
    const without = rows.filter((r) => r.t !== "file-end");
    expect(total(rows) - total(without), `seed ${seed}`).toBe(rows.filter((r) => r.t === "file").length);
  }
});

test("a line row can be found again by its position", () => {
  for (const seed of SEEDS.slice(0, 40)) {
    const rows = buildRows(generate(seed).input);
    let at = 0;
    rows.forEach((r, i) => {
      expect(lineRowAt(rows, at)).toEqual({ i, line: 0 });
      at += lineRows(r);
      if (lineRows(r) > 0) expect(lineRowAt(rows, at - 1)).toEqual({ i, line: lineRows(r) - 1 });
    });
    expect(lineRowAt(rows, at)).toBeNull();
  }
});

function one(over: Partial<RowInput> = {}) {
  const hunk: Hunk = { id: "h1", oldStart: 1, oldLines: 1, newStart: 1, newLines: 4, header: "", adds: 3, dels: 0, count: 5 };
  const file: FileDiff = { path: "a.ts", status: "modified", adds: 3, dels: 1, hunks: [hunk] };
  const body: Line[] = [
    { k: "-", o: 1, t: "old" },
    { k: "+", n: 1, t: "one" },
    { k: "+", n: 2, t: "two" },
    { k: "+", n: 3, t: "three" },
    { k: " ", o: 2, n: 4, t: "four" },
  ];
  const input: RowInput = {
    sections: [{ key: "s", title: "S", body: "", auto: false, hunks: [{ file: "a.ts", hunkId: "h1" }] }],
    files: new Map([["a.ts", file]]),
    hunks: new Map([["h1", { file, hunk }]]),
    viewed: new Set(),
    readOnly: false,
    canComment: true,
    showViewed: false,
    wrap: false,
    collapsedFiles: new Set(),
    expandedGenerated: new Set(),
    extraCtx: new Map(),
    bodies: new Map([["h1", body]]),
    ownRows: new Map(),
    threads: new Map(),
    annotations: new Map(),
    composer: null,
    ...over,
  };
  return buildRows(input);
}

const shape = (rows: Row[]) => rows.map((r) => (r.t === "lines" || r.t === "ctx" ? `${r.t}:${r.from}-${r.to}` : r.t));

test("threads, annotations and the composer sit under the line they belong to, inside the card", () => {
  const thread = [{ id: 1 } as Comment];
  const note: Annotation = { path: "a.ts", startLine: 2, endLine: 2, level: "notice", message: "note" };
  expect(shape(one({ threads: new Map([["h1:LEFT:1", thread]]), annotations: indexAnnotations([note]), composer: { hunkId: "h1", line: 3, side: "RIGHT" } }))).toEqual([
    "section",
    "file",
    "hunk",
    "lines:0-1",
    "thread",
    "lines:1-3",
    "annotation",
    "lines:3-4",
    "composer",
    "lines:4-5",
    "file-end",
  ]);
  expect(shape(one({ composer: { hunkId: "h1", line: 3, side: "RIGHT" }, canComment: false }))).toEqual(["section", "file", "hunk", "lines:0-5", "file-end"]);
});

test("a line opened on its own, context above a hunk, and section evidence get their own rows", () => {
  expect(shape(one({ ownRows: new Map([["h1", new Set([2])]]), extraCtx: new Map([["h1", { start: 1, lines: ["x", "y"] }]]), sectionEvidence: new Map([["s", true]]) }))).toEqual([
    "section",
    "evidence",
    "file",
    "hunk",
    "ctx:0-2",
    "lines:0-2",
    "lines:2-3",
    "lines:3-5",
    "file-end",
  ]);
});

test("a viewed file is its cap and its foot, and a read-only diff has no section row", () => {
  expect(shape(one({ viewed: new Set(["h1"]) }))).toEqual(["section", "file", "file-end"]);
  expect(shape(one({ viewed: new Set(["h1"]), showViewed: true }))).toEqual(["section", "file", "hunk", "lines:0-5", "file-end"]);
  expect(shape(one({ readOnly: true, sectionEvidence: new Map([["s", true]]) }))).toEqual(["file", "hunk", "lines:0-5", "file-end"]);
});

test("the height estimate covers every row of an expanded diff", () => {
  for (const seed of SEEDS) {
    const { manifest, input } = generate(seed);
    const rows = buildRows({ ...input, readOnly: true, viewed: new Set(), wrap: false, collapsedFiles: new Set(), expandedGenerated: new Set(input.sections.flatMap((s) => manifest.files.map((f) => `${s.key}:${f.path}:1`))) });
    const fits = rows.every((r) => r.t !== "file" || r.part === 1);
    const unsplit = new Set(rows.flatMap((r) => (r.t === "file" ? [r.file.path] : []))).size === rows.filter((r) => r.t === "file").length;
    if (!fits || !unsplit) continue;
    for (const lineH of [LINE_H, LINE_H_COARSE]) expect(estimateDiffHeight(manifest, lineH), `seed ${seed}`).toBeGreaterThanOrEqual(rows.reduce((n, r) => n + estimateRow(r, lineH), 0) - manifest.files.length * 10);
  }
  expect([FILE_H, HUNK_H, FILE_END_H, LINE_H, LINE_H_COARSE]).toEqual([44, 30, 20, 22, 26]);
});

test("row heights mirror the tokens the stylesheet draws them with", async () => {
  const css = await Bun.file(new URL("../src/tokens.css", import.meta.url)).text();
  const px = (name: string) => Number(new RegExp(`${name}:\\s*(\\d+)px`).exec(css)?.[1]);
  expect([px("--file-h"), px("--hunk-h"), px("--file-gap"), px("--line-h")]).toEqual([FILE_H, HUNK_H, FILE_END_H, LINE_H]);
});
