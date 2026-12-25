export type Opening = { longestFrame: number; openedMs: number };

export function largePRTiming(openings: Opening[]) {
  if (openings.length !== 3 || openings.some(({ openedMs, longestFrame }) =>
    !Number.isFinite(openedMs) || openedMs < 0 || !Number.isFinite(longestFrame) || longestFrame < 0)) {
    throw new Error("Expected three valid large PR opening measurements");
  }
  const budgets = [
    { label: "Slowest opening", value: Math.max(...openings.map(o => o.openedMs)), limit: 300 },
    { label: "Fastest opening", value: Math.min(...openings.map(o => o.openedMs)), limit: 100 },
    { label: "Longest frame", value: Math.max(...openings.map(o => o.longestFrame)), limit: 120 },
  ];
  const lines = budgets.map(({ label, value, limit }) =>
    `${label} was ${value.toFixed(1)} ms (target < ${limit} ms) — ${value < limit ? "pass" : "miss"}`);
  const summary = [
    "### 300,000-line PR",
    "",
    ...lines.map(line => `- ${line}`),
    "",
    "| Opening | Time to visible text (ms) | Longest frame (ms) |",
    "| --- | ---: | ---: |",
    ...openings.map(({ openedMs, longestFrame }, i) => `| ${i + 1} | ${openedMs.toFixed(1)} | ${longestFrame.toFixed(1)} |`),
    "",
  ].join("\n");
  return { summary, misses: lines.filter((_, i) => budgets[i].value >= budgets[i].limit) };
}
