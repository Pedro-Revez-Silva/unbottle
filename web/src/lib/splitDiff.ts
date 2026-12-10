import type { Line } from "./api";

export type SplitCell = { line: Line; index: number };
export type SplitPair = { left?: SplitCell; right?: SplitCell };

export const DIFF_LAYOUTS = ["unified", "split"] as const;
export type DiffLayout = (typeof DIFF_LAYOUTS)[number];
export const DIFF_LAYOUT_KEY = "unbottle.diffLayout";
export const SPLIT_MIN_W = 960;

export function pairHunkLines(lines: readonly Line[]): SplitPair[] {
  const pairs: SplitPair[] = [];
  const cell = (index: number): SplitCell => ({ line: lines[index], index });
  let i = 0;
  while (i < lines.length) {
    const dels = i;
    while (i < lines.length && lines[i].k === "-") i++;
    const adds = i;
    while (i < lines.length && lines[i].k === "+") i++;
    if (i === dels) {
      pairs.push({ left: cell(i), right: cell(i) });
      i++;
      continue;
    }
    const size = Math.max(adds - dels, i - adds);
    for (let j = 0; j < size; j++) {
      const pair: SplitPair = {};
      if (dels + j < adds) pair.left = cell(dels + j);
      if (adds + j < i) pair.right = cell(adds + j);
      pairs.push(pair);
    }
  }
  return pairs;
}

const paired = new WeakMap<readonly Line[], SplitPair[]>();
const pairLookup = new WeakMap<readonly SplitPair[], Map<number, number>>();

export function pairsFor(lines: readonly Line[]): SplitPair[] {
  let pairs = paired.get(lines);
  if (!pairs) paired.set(lines, (pairs = pairHunkLines(lines)));
  return pairs;
}

export function pairOf(pairs: readonly SplitPair[], index: number) {
  let map = pairLookup.get(pairs);
  if (!map) {
    map = new Map<number, number>();
    for (let i = 0; i < pairs.length; i++) {
      const p = pairs[i];
      if (p.left) map.set(p.left.index, i);
      if (p.right) map.set(p.right.index, i);
    }
    pairLookup.set(pairs, map);
  }
  return map.get(index) ?? -1;
}
