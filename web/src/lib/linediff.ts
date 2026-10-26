// A small line diff for the lab's file views (whole files of at most 1 MiB). Longest common
// subsequence over lines; above a size budget it reports the files as replaced instead of
// spending seconds in the browser.
export type DiffLine = { k: " " | "+" | "-"; t: string; o?: number; n?: number };

const split = (s: string) => {
  if (s === "") return [];
  const lines = s.split("\n");
  if (lines[lines.length - 1] === "") lines.pop();
  return lines;
};

export function lineDiff(before: string, after: string, budget = 4_000_000): { lines: DiffLine[]; approximate: boolean } {
  const a = split(before);
  const b = split(after);
  // Trim the common start and end: most edits are local.
  let start = 0;
  while (start < a.length && start < b.length && a[start] === b[start]) start++;
  let end = 0;
  while (end < a.length - start && end < b.length - start && a[a.length - 1 - end] === b[b.length - 1 - end]) end++;
  const am = a.slice(start, a.length - end);
  const bm = b.slice(start, b.length - end);
  const out: DiffLine[] = [];
  for (let i = 0; i < start; i++) out.push({ k: " ", t: a[i], o: i + 1, n: i + 1 });
  let approximate = false;
  if (am.length * bm.length > budget) {
    approximate = true;
    am.forEach((t, i) => out.push({ k: "-", t, o: start + i + 1 }));
    bm.forEach((t, j) => out.push({ k: "+", t, n: start + j + 1 }));
  } else {
    const w = bm.length + 1;
    const dp = new Uint32Array((am.length + 1) * w);
    for (let i = am.length - 1; i >= 0; i--)
      for (let j = bm.length - 1; j >= 0; j--)
        dp[i * w + j] = am[i] === bm[j] ? dp[(i + 1) * w + j + 1] + 1 : Math.max(dp[(i + 1) * w + j], dp[i * w + j + 1]);
    let i = 0;
    let j = 0;
    while (i < am.length || j < bm.length) {
      if (i < am.length && j < bm.length && am[i] === bm[j]) {
        out.push({ k: " ", t: am[i], o: start + i + 1, n: start + j + 1 });
        i++;
        j++;
      } else if (j < bm.length && (i === am.length || dp[i * w + j + 1] >= dp[(i + 1) * w + j])) {
        out.push({ k: "+", t: bm[j], n: start + j + 1 });
        j++;
      } else {
        out.push({ k: "-", t: am[i], o: start + i + 1 });
        i++;
      }
    }
  }
  for (let e = end; e > 0; e--) out.push({ k: " ", t: a[a.length - e], o: a.length - e + 1, n: b.length - e + 1 });
  return { lines: out, approximate };
}
