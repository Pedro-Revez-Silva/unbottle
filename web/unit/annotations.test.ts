import { describe, expect, test } from "bun:test";
import type { Annotation } from "../src/lib/api";
import { annotationsAt, indexAnnotations } from "../src/lib/annotations";

const ann = (a: Partial<Annotation>): Annotation => ({ path: "a.go", startLine: 1, endLine: 1, level: "failure", message: "m", ...a });

describe("annotations in the diff", () => {
  const anns = [
    ann({ path: "a.go", startLine: 3, endLine: 3, message: "added line" }),
    ann({ path: "a.go", startLine: 4, endLine: 6, message: "a range" }),
    ann({ path: "a.go", startLine: 2, endLine: 2, side: "left", message: "deleted line" }),
    ann({ path: "new.go", startLine: 1, endLine: 1, message: "renamed, new side" }),
    ann({ path: "old.go", startLine: 5, endLine: 5, side: "left", message: "renamed, old side" }),
    ann({ path: "new.go", startLine: 7, endLine: 7, side: "left", message: "old side under the new name" }),
    ann({ path: "elsewhere.go", startLine: 1, endLine: 1, message: "not in the diff" }),
  ];
  const index = indexAnnotations(anns);
  const at = (file: { path: string; oldPath?: string }, k: " " | "+" | "-", o?: number, n?: number) => annotationsAt(index, file, { k, o, n })?.map((a) => a.message);

  test("an added line gets its annotation, on the new side only", () => {
    expect(at({ path: "a.go" }, "+", undefined, 3)).toEqual(["added line"]);
    expect(at({ path: "a.go" }, "-", 3, undefined)).toBeUndefined();
  });
  test("a range shows under its last line", () => {
    expect(at({ path: "a.go" }, " ", 6, 6)).toEqual(["a range"]);
    expect(at({ path: "a.go" }, " ", 4, 4)).toBeUndefined();
  });
  test("a deleted line's annotation is on the old side", () => {
    expect(at({ path: "a.go" }, "-", 2, undefined)).toEqual(["deleted line"]);
    expect(at({ path: "a.go" }, "+", undefined, 2)).toBeUndefined();
  });
  test("a renamed file matches the new path on the new side and the old path on the old side", () => {
    const f = { path: "new.go", oldPath: "old.go" };
    expect(at(f, "+", undefined, 1)).toEqual(["renamed, new side"]);
    expect(at(f, "-", 5, undefined)).toEqual(["renamed, old side"]);
    expect(at(f, "-", 7, undefined), "the old side of a renamed file only had the old path").toBeUndefined();
  });
  test("a path the diff doesn't contain is never drawn", () => {
    for (const k of [" ", "+", "-"] as const) expect(at({ path: "a.go" }, k, 1, 1)).toBeUndefined();
    expect(index.get("right:elsewhere.go:1")?.length).toBe(1);
  });
});
