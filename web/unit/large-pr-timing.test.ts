import { expect, test } from "bun:test";
import { largePRTiming } from "../e2e/large-pr-timing";

const fast = { openedMs: 99, longestFrame: 0 };

test("one fast opening is enough when every opening and frame stays within budget", () => {
  const slow = { openedMs: 299, longestFrame: 119 };
  expect(largePRTiming([slow, fast, slow]).misses).toEqual([]);
});

test("all three timing limits are exclusive and independent", () => {
  const { misses } = largePRTiming([
    { openedMs: 300, longestFrame: 0 },
    { openedMs: 100, longestFrame: 0 },
    { openedMs: 150, longestFrame: 120 },
  ]);
  expect(misses).toHaveLength(3);
});

test.each([393.9, 488])("a slow CI opening of %d ms is reported alongside both other openings", (openedMs) => {
  const { summary, misses } = largePRTiming([{ openedMs, longestFrame: 80 }, fast, fast]);
  expect(misses).toHaveLength(1);
  expect(misses[0]).toContain(`Slowest opening was ${openedMs.toFixed(1)} ms`);
  expect(summary).toContain("| 3 | 99.0 | 0.0 |");
});

test("missing and invalid measurements fail even when timing misses are advisory", () => {
  expect(() => largePRTiming([fast, fast])).toThrow();
  expect(() => largePRTiming([fast, fast, { openedMs: NaN, longestFrame: 0 }])).toThrow();
  expect(() => largePRTiming([fast, fast, { openedMs: 1, longestFrame: -1 }])).toThrow();
});
