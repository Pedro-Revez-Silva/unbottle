/// <reference lib="webworker" />
import { createHighlighter, type Highlighter, type BundledLanguage } from "shiki";

// Highlighting runs here so scrolling a huge diff never blocks the main thread.
// Each hunk is tokenized as two contiguous blocks (old side, new side) so multi-line
// constructs like block comments and template strings colour correctly.

type Req = { id: number; lang: string; lines: { k: string; t: string }[] };
export type Token = { c?: string; t: string };
type Res = { id: number; tokens: Token[][] | null };

let hl: Promise<Highlighter> | null = null;
const loaded = new Set<string>();
const THEME = "github-dark";

function highlighter() {
  hl ??= createHighlighter({ themes: [THEME], langs: [] });
  return hl;
}

async function ensureLang(h: Highlighter, lang: string) {
  if (loaded.has(lang)) return true;
  try {
    await h.loadLanguage(lang as BundledLanguage);
    loaded.add(lang);
    return true;
  } catch {
    return false;
  }
}

function tokenize(h: Highlighter, lang: string, text: string): Token[][] {
  return h.codeToTokens(text, { lang: lang as BundledLanguage, theme: THEME }).tokens.map((line) =>
    line.map((t) => ({ c: t.color, t: t.content })),
  );
}

self.onmessage = async (e: MessageEvent<Req>) => {
  const { id, lang, lines } = e.data;
  try {
    const h = await highlighter();
    if (!(await ensureLang(h, lang))) {
      (self as unknown as Worker).postMessage({ id, tokens: null } satisfies Res);
      return;
    }
    const oldIdx: number[] = [];
    const newIdx: number[] = [];
    const oldText: string[] = [];
    const newText: string[] = [];
    lines.forEach((l, i) => {
      if (l.k !== "+") {
        oldIdx.push(i);
        oldText.push(l.t);
      }
      if (l.k !== "-") {
        newIdx.push(i);
        newText.push(l.t);
      }
    });
    const out: Token[][] = new Array(lines.length);
    const oldTok = oldText.length ? tokenize(h, lang, oldText.join("\n")) : [];
    const newTok = newText.length ? tokenize(h, lang, newText.join("\n")) : [];
    oldIdx.forEach((li, j) => (out[li] = oldTok[j] ?? [{ t: lines[li].t }]));
    newIdx.forEach((li, j) => (out[li] = newTok[j] ?? [{ t: lines[li].t }]));
    (self as unknown as Worker).postMessage({ id, tokens: out } satisfies Res);
  } catch {
    (self as unknown as Worker).postMessage({ id, tokens: null } satisfies Res);
  }
};
