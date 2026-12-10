import type { Annotation, Line } from "./api";

export type AnnotationIndex = Map<string, Annotation[]>;

const key = (side: "left" | "right", path: string, line: number) => `${side}:${path}:${line}`;

export function indexAnnotations(anns: Annotation[]): AnnotationIndex {
  const m: AnnotationIndex = new Map();
  for (const a of anns) {
    const k = key(a.side === "left" ? "left" : "right", a.path, a.endLine || a.startLine);
    m.set(k, [...(m.get(k) ?? []), a]);
  }
  return m;
}

export function annotationsOnSide(index: AnnotationIndex, file: { path: string; oldPath?: string }, l: Pick<Line, "k" | "o" | "n">, side: "LEFT" | "RIGHT"): Annotation[] | undefined {
  if (side === "RIGHT") {
    if (!l.n || l.k === "-") return undefined;
    const found = index.get(key("right", file.path, l.n));
    return found?.length ? found : undefined;
  }
  if (!l.o || l.k === "+") return undefined;
  const found = index.get(key("left", file.oldPath ?? file.path, l.o));
  return found?.length ? found : undefined;
}

export function annotationsAt(index: AnnotationIndex, file: { path: string; oldPath?: string }, l: Pick<Line, "k" | "o" | "n">): Annotation[] | undefined {
  const found: Annotation[] = [
    ...(annotationsOnSide(index, file, l, "RIGHT") ?? []),
    ...(annotationsOnSide(index, file, l, "LEFT") ?? []),
  ];
  return found.length ? found : undefined;
}
