import { expect, test } from "bun:test";
import type { Line } from "../src/lib/api";
import { pairHunkLines, pairOf, pairsFor, type SplitPair } from "../src/lib/splitDiff";

function hunk(kinds: string): Line[] {
  let o = 0;
  let n = 0;
  return [...kinds].map((k, i): Line => {
    if (k === "-") return { k, o: ++o, t: `gone ${i}` };
    if (k === "+") return { k, n: ++n, t: `new ${i}` };
    return { k: " ", o: ++o, n: ++n, t: `same ${i}` };
  });
}

const shape = (pairs: SplitPair[]) => pairs.map(({ left, right }) => `${left?.index ?? "."}|${right?.index ?? "."}`);
const paired = (kinds: string) => shape(pairHunkLines(hunk(kinds)));

test("an unchanged line is on both sides, and is the same line on each", () => {
  const lines = hunk("  ");
  expect(pairHunkLines(lines)).toEqual([
    { left: { line: lines[0], index: 0 }, right: { line: lines[0], index: 0 } },
    { left: { line: lines[1], index: 1 }, right: { line: lines[1], index: 1 } },
  ]);
});

test("deleted lines sit beside the added lines that follow them, and the shorter side is left empty", () => {
  expect(paired("--++")).toEqual(["0|2", "1|3"]);
  expect(paired("---+")).toEqual(["0|3", "1|.", "2|."]);
  expect(paired("-+++")).toEqual(["0|1", ".|2", ".|3"]);
  const [, second] = pairHunkLines(hunk("--+"));
  expect("right" in second).toBe(false);
});

test("lines that are only added or only deleted leave the other side empty", () => {
  expect(paired("+++")).toEqual([".|0", ".|1", ".|2"]);
  expect(paired("---")).toEqual(["0|.", "1|.", "2|."]);
});

test("added lines are never pulled up beside deleted lines that come after them", () => {
  expect(paired("++--")).toEqual([".|0", ".|1", "2|.", "3|."]);
  expect(paired("-+-+")).toEqual(["0|1", "2|3"]);
  expect(paired("- +")).toEqual(["0|.", "1|1", ".|2"]);
});

test("a mixed hunk keeps every line's original index", () => {
  expect(paired(" -- +-+++ ")).toEqual(["0|0", "1|.", "2|.", "3|3", ".|4", "5|6", ".|7", ".|8", "9|9"]);
});

test("an empty hunk has no rows", () => {
  expect(pairHunkLines([])).toEqual([]);
});

test("a hunk is paired once, and its rows are found again by a line of either side", () => {
  const lines = hunk(" --+");
  const pairs = pairsFor(lines);
  expect(pairsFor(lines)).toBe(pairs);
  expect(pairsFor([...lines])).toEqual(pairs);
  expect([0, 1, 2, 3, 4].map((i) => pairOf(pairs, i))).toEqual([0, 1, 2, 1, -1]);
});

function rng(seed: number) {
  let s = seed >>> 0;
  return () => {
    s = (Math.imul(s, 1664525) + 1013904223) >>> 0;
    return s / 4294967296;
  };
}

test("no line is lost, repeated, moved to the wrong side or put out of order", () => {
  for (let seed = 1; seed <= 400; seed++) {
    const next = rng(seed);
    const lines = hunk(Array.from({ length: Math.floor(next() * 60) }, () => " +-"[Math.floor(next() * 3)]).join(""));
    const pairs = pairHunkLines(lines);
    const side = (kind: string) => lines.flatMap((line, index) => (line.k === " " || line.k === kind ? [{ line, index }] : []));
    expect(pairs.flatMap((p) => p.left ?? []), `seed ${seed}, old side`).toEqual(side("-"));
    expect(pairs.flatMap((p) => p.right ?? []), `seed ${seed}, new side`).toEqual(side("+"));
    for (const { left, right } of pairs) {
      expect(!!left || !!right, `seed ${seed}`).toBe(true);
      if (left?.line.k === " " || right?.line.k === " ") expect(left?.index, `seed ${seed}`).toBe(right?.index);
      else if (left && right) expect(left.index, `seed ${seed}`).toBeLessThan(right.index);
    }
  }
});
