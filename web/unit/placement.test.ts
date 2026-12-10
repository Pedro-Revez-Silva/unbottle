import { describe, expect, test } from "bun:test";
import type { Comment, DiffManifest, Hunk } from "../src/lib/api";
import { anchorOf, earlierByFile, earlierNote, whereabouts, writtenOn } from "../src/lib/placement";

const H = "f".repeat(40);
const A = "a".repeat(40);
const hunk = (id: string, newStart: number, newLines: number): Hunk => ({ id, oldStart: newStart, oldLines: newLines, newStart, newLines, header: "", adds: 0, dels: 0, count: newLines });
const manifest: DiffManifest = {
  from: "b".repeat(40), to: H, adds: 0, dels: 0, lines: 0,
  files: [{ path: "a.go", status: "modified", adds: 1, dels: 1, hunks: [hunk("h1", 1, 8), hunk("h2", 30, 5)] }],
};
const comment = (c: Partial<Comment>): Comment => ({ id: 1, author: "r", body: "b", resolved: false, createdAt: "", filePath: "a.go", line: 4, side: "RIGHT", commitSha: A, hunkId: "h1", ...c });

describe("where a line comment from an earlier revision is drawn", () => {
  test("same hunk shifted: drawn at its line on the shown revision, not at the stored number", () => {
    const c = comment({ placement: { revision: H, path: "a.go", line: 6, side: "RIGHT", writtenText: "var y = 2" } });
    expect(whereabouts(c, manifest)).toEqual({ kind: "followed", hunkId: "h1", path: "a.go", line: 6 });
  });

  test("hunk changed: drawn in whichever hunk now holds its line", () => {
    const c = comment({ hunkId: "gone", placement: { revision: H, path: "a.go", line: 31, side: "RIGHT" } });
    expect(whereabouts(c, manifest)).toEqual({ kind: "followed", hunkId: "h2", path: "a.go", line: 31 });
  });

  test("no hunk at that line: not drawn, and counted for its file", () => {
    const c = comment({ placement: { revision: H, path: "a.go", line: 20, side: "RIGHT" } });
    expect(whereabouts(c, manifest)).toEqual({ kind: "earlier", reason: "outside" });
    expect(earlierByFile([c], manifest).get("a.go")).toBe(1);
  });

  test("a line that changed is never drawn", () => {
    const c = comment({ placement: { revision: H, reason: "changed", writtenText: "var y = 2" } });
    expect(whereabouts(c, manifest)).toEqual({ kind: "earlier", reason: "changed" });
  });

  test("a placement made for another head is not trusted", () => {
    const c = comment({ placement: { revision: "c".repeat(40), path: "a.go", line: 6, side: "RIGHT" } });
    expect(whereabouts(c, manifest)).toEqual({ kind: "earlier", reason: "not_placed" });
  });

  test("a comment without a placement is placed as before", () => {
    expect(whereabouts(comment({ commitSha: H }), manifest)).toEqual({ kind: "as-written" });
  });

  test("the label and the mark name the revision in the same words", () => {
    const c = comment({});
    expect(writtenOn(c)).toBe("Written on aaaaaaa");
    expect(earlierNote(c, "changed").startsWith(writtenOn(c))).toBe(true);
  });

  test("replies are not counted for the file", () => {
    const root = comment({ placement: { revision: H, reason: "changed" } });
    const reply = comment({ id: 2, parentId: 1, placement: undefined, commitSha: H });
    expect(earlierByFile([root, reply], manifest).get("a.go")).toBe(1);
  });

  test("comments read before a push are not drawn on the new head until they are read again", () => {
    const c = comment({ commitSha: "e".repeat(40) });
    expect(whereabouts(c, manifest)).toEqual({ kind: "earlier", reason: "not_placed" });
    expect(earlierByFile([c], manifest).get("a.go")).toBe(1);
  });

  test("a comment on a renamed file is counted under the file's name on screen", () => {
    const renamed: DiffManifest = { ...manifest, files: [{ path: "b.go", oldPath: "a.go", status: "renamed", adds: 0, dels: 0, hunks: [] }] };
    const c = comment({ placement: { revision: H, path: "b.go", line: 4, side: "RIGHT" } });
    expect(whereabouts(c, renamed)).toEqual({ kind: "earlier", reason: "outside" });
    const counts = earlierByFile([c], renamed);
    expect(counts.get("b.go")).toBe(1);
    expect(counts.get("a.go")).toBeUndefined();
  });

  test("a comment on the head shown is placed as before, whatever an older placement said", () => {
    const c = comment({ commitSha: H, placement: { revision: "c".repeat(40), reason: "changed" } });
    expect(whereabouts(c, manifest)).toEqual({ kind: "as-written" });
  });

  test("a changed line in a renamed file is counted under the file's name on screen", () => {
    const c = comment({ placement: { revision: H, path: "b.go", reason: "changed" } });
    expect(earlierByFile([c], manifest).get("b.go")).toBe(1);
    expect(earlierByFile([c], manifest).get("a.go")).toBeUndefined();
  });
});

describe("the diff line a comment is anchored to", () => {
  const files = new Map(manifest.files.map((f) => [f.path, f]));
  const hunks = new Set(["h1", "h2"]);
  const at = (c: Comment, where = whereabouts(c, manifest)) => anchorOf(c, where, files, hunks);

  test("a comment on the revision on screen keeps its own hunk, side and line", () => {
    expect(at(comment({ commitSha: H, side: "LEFT" }))).toEqual({ hunkId: "h1", side: "LEFT", line: 4 });
  });

  test("without a known hunk, the hunk covering its line in that file is used", () => {
    expect(at(comment({ commitSha: H, hunkId: undefined, line: 34 }))).toEqual({ hunkId: "h2", side: "RIGHT", line: 34 });
    expect(at(comment({ commitSha: H, hunkId: "gone", line: 35 }))).toBeUndefined();
    expect(at(comment({ commitSha: H, hunkId: undefined, filePath: "other.go" }))).toBeUndefined();
  });

  test("a followed comment is anchored where its line is now, on the new side", () => {
    const c = comment({ placement: { revision: H, path: "a.go", line: 31, side: "RIGHT" } });
    expect(at(c)).toEqual({ hunkId: "h2", side: "RIGHT", line: 31 });
  });

  test("a comment left on an earlier version, or on the whole PR, has no line", () => {
    expect(at(comment({ placement: { revision: H, reason: "changed" } }))).toBeUndefined();
    expect(at(comment({ commitSha: H, filePath: undefined }))).toBeUndefined();
  });
});
