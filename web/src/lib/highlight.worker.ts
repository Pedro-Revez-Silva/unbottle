/// <reference lib="webworker" />
import { createCssVariablesTheme, createHighlighterCore, type HighlighterCore } from "shiki/core";
import { createJavaScriptRegexEngine } from "shiki/engine/javascript";
import { bundledLanguages } from "shiki/langs";

// Highlighting runs here so scrolling a huge diff never blocks the main thread.
// Each hunk is tokenized as two contiguous blocks (old side, new side) so multi-line
// constructs like block comments and template strings colour correctly.
// The JavaScript regex engine avoids downloading and compiling Oniguruma's WASM build
// (about 620 KB) before the first line can be coloured; grammars still load on demand.

type Req = { id: number; lang: string; lines: { k: string; t: string }[] };
export type Token = { c?: string; t: string };
type Res = { id: number; tokens: Token[][] | null };

let hl: Promise<HighlighterCore> | null = null;
const loaded = new Set<string>();
const THEME = "unbottle";

const base = createCssVariablesTheme({ name: THEME, variablePrefix: "--shiki-", fontStyle: false });
const theme: typeof base = {
  ...base,
  tokenColors: [
    ...(base.tokenColors ?? []),
    {
      scope: ["entity.name.type", "entity.other.inherited-class", "support.type.builtin", "support.type.primitive", "support.class", "storage.type.numeric", "storage.type.string", "storage.type.boolean", "storage.type.error"],
      settings: { foreground: "var(--shiki-token-type)" },
    },
  ],
};

function highlighter() {
  hl ??= createHighlighterCore({ themes: [theme], langs: [], engine: createJavaScriptRegexEngine({ forgiving: true }) });
  return hl;
}

async function ensureLang(h: HighlighterCore, lang: string) {
  if (loaded.has(lang)) return true;
  const grammar = bundledLanguages[lang as keyof typeof bundledLanguages];
  if (!grammar) return false;
  try {
    await h.loadLanguage(grammar());
    loaded.add(lang);
    return true;
  } catch {
    return false;
  }
}

function tokenize(h: HighlighterCore, lang: string, text: string): Token[][] {
  return h.codeToTokens(text, { lang, theme: THEME }).tokens.map((line) =>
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
    // A plain file (no diff sides) is one block, tokenized once.
    if (lines.every((l) => l.k === " ")) {
      const tok = lines.length ? tokenize(h, lang, lines.map((l) => l.t).join("\n")) : [];
      lines.forEach((l, i) => (out[i] = tok[i] ?? [{ t: l.t }]));
      (self as unknown as Worker).postMessage({ id, tokens: out } satisfies Res);
      return;
    }
    const oldTok = oldText.length ? tokenize(h, lang, oldText.join("\n")) : [];
    const newTok = newText.length ? tokenize(h, lang, newText.join("\n")) : [];
    oldIdx.forEach((li, j) => (out[li] = oldTok[j] ?? [{ t: lines[li].t }]));
    newIdx.forEach((li, j) => (out[li] = newTok[j] ?? [{ t: lines[li].t }]));
    (self as unknown as Worker).postMessage({ id, tokens: out } satisfies Res);
  } catch {
    (self as unknown as Worker).postMessage({ id, tokens: null } satisfies Res);
  }
};
