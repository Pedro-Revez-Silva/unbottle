import { useEffect, useMemo, useState } from "react";
import type { Line } from "./api";
import type { Token } from "./highlight.worker";

export type { Token };

const EXT: Record<string, string> = {
  ts: "typescript", tsx: "tsx", js: "javascript", jsx: "jsx", mjs: "javascript", cjs: "javascript",
  go: "go", rs: "rust", py: "python", rb: "ruby", java: "java", kt: "kotlin", scala: "scala", swift: "swift",
  c: "c", h: "c", cpp: "cpp", cc: "cpp", hpp: "cpp", cs: "csharp", php: "php",
  json: "json", yml: "yaml", yaml: "yaml", toml: "toml", md: "markdown", mdx: "mdx",
  css: "css", scss: "scss", html: "html", vue: "vue", svelte: "svelte",
  sql: "sql", sh: "bash", bash: "bash", zsh: "bash", dockerfile: "docker", tf: "hcl", proto: "proto", graphql: "graphql",
  xml: "xml", lua: "lua", ex: "elixir", exs: "elixir", dart: "dart",
};

export function langFor(path: string): string | null {
  const base = path.split("/").pop()!.toLowerCase();
  if (base === "dockerfile") return "docker";
  if (base === "makefile") return "make";
  const ext = base.includes(".") ? base.split(".").pop()! : "";
  return EXT[ext] ?? null;
}

let worker: Worker | null = null;
let seq = 0;
const pending = new Map<number, (t: Token[][] | null) => void>();
const cache = new Map<string, Token[][] | null>();
// Every line row of a hunk asks for the same tokens; share one worker request per hunk.
const inflight = new Map<string, Promise<Token[][] | null>>();

function resetWorker() {
  if (worker) {
    try {
      worker.terminate();
    } catch {
      // Ignore termination errors.
    }
    worker = null;
  }
  const callbacks = [...pending.values()];
  pending.clear();
  inflight.clear();
  for (const cb of callbacks) cb(null);
}

function getWorker() {
  if (!worker) {
    worker = new Worker(new URL("./highlight.worker.ts", import.meta.url), { type: "module" });
    worker.onmessage = (e: MessageEvent<{ id: number; tokens: Token[][] | null }>) => {
      pending.get(e.data.id)?.(e.data.tokens);
      pending.delete(e.data.id);
    };
    worker.onerror = resetWorker;
    worker.onmessageerror = resetWorker;
  }
  return worker;
}

function highlight(key: string, lang: string, lines: Line[]): Promise<Token[][] | null> {
  if (cache.has(key)) return Promise.resolve(cache.get(key)!);
  let p = inflight.get(key);
  if (!p) {
    p = new Promise((resolve) => {
      const id = ++seq;
      pending.set(id, (t) => {
        cache.set(key, t);
        inflight.delete(key);
        if (cache.size > 2000) cache.delete(cache.keys().next().value!);
        resolve(t);
      });
      getWorker().postMessage({ id, lang, lines: lines.map((l) => ({ k: l.k, t: l.t })) });
    });
    inflight.set(key, p);
  }
  return p;
}

// Highlights a whole text file (the code browser). key must change with the content, e.g.
// the blob's object ID; files beyond the line cap stay plain.
export function useHighlightFile(key: string, path: string, text: string[] | undefined): Token[][] | null {
  const lines = useMemo(() => text?.map((t): Line => ({ k: " ", t })), [text]);
  return useHighlight(`file:${key}`, path, lines);
}

export function useHighlight(hunkId: string, path: string, lines: Line[] | undefined): Token[][] | null {
  const lang = langFor(path);
  const key = `${hunkId}:${lang}`;
  const [tokens, setTokens] = useState<Token[][] | null>(() => cache.get(key) ?? null);
  useEffect(() => {
    if (!lang || !lines || lines.length > 4000) return;
    let live = true;
    highlight(key, lang, lines).then((t) => live && setTokens(t));
    return () => {
      live = false;
    };
  }, [key, lang, lines]);
  return tokens;
}
