import { useEffect, useRef, useState } from "react";
import type { DiagramStep } from "../lib/api";
import type { Focus } from "./DiffView";

// Mermaid is large; load it only when a diagram is shown.
// Mermaid 12 defaults every diagram to the ELK layout, a further ~1.5 MB download and a
// slower layout pass. Default to dagre (Mermaid's classic layout); a diagram can still ask
// for ELK with %%{init: {"layout": "elk"}}%% or frontmatter, which loads it on demand.
let mermaidP: Promise<typeof import("mermaid").default> | null = null;
function loadMermaid() {
  mermaidP ??= import("mermaid").then((m) => {
    m.default.initialize({ startOnLoad: false, theme: "dark", securityLevel: "strict", fontFamily: "inherit", layout: "dagre" });
    return m.default;
  });
  return mermaidP;
}

let renderSeq = 0;

// Collects stable identities for diagram elements so we can tell which ones a step introduced.
function elementKeys(svg: SVGElement): Map<string, Element> {
  const m = new Map<string, Element>();
  svg.querySelectorAll("g.node, g.cluster, g.actor, rect.actor, g.edgePath, path.flowchart-link, g.edgeLabel, .messageLine0, .messageLine1, .messageText, .note, text.actor").forEach((el, i) => {
    const id = el.getAttribute("id") ?? el.getAttribute("data-id") ?? "";
    const key = (id.replace(/^mermaid-\d+-/, "").replace(/-\d+$/, "") || el.tagName + ":" + (el.textContent ?? "").trim() || "i" + i) + "|" + el.getAttribute("class");
    m.set(key, el);
  });
  return m;
}

// Animated diagram: each step is a full Mermaid source. Elements new in a step animate in,
// and the step's code anchor is focused in the diff so the picture and the code move together.
export function DiagramPlayer({
  steps,
  onFocus,
  follow,
}: {
  steps: DiagramStep[];
  onFocus: (f: Focus) => void;
  follow: boolean;
}) {
  const [i, setI] = useState(0);
  const [playing, setPlaying] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const host = useRef<HTMLDivElement>(null);
  const prevKeys = useRef<Set<string>>(new Set());
  const prevStep = useRef(-1);

  useEffect(() => {
    let live = true;
    const step = steps[i];
    if (!step) return;
    loadMermaid()
      .then((mermaid) => mermaid.render(`unbottle-d${++renderSeq}`, step.source))
      .then(({ svg }) => {
        if (!live || !host.current) return;
        host.current.innerHTML = svg;
        setErr(null);
        const el = host.current.querySelector("svg");
        if (!el) return;
        const keys = elementKeys(el);
        const forward = i === prevStep.current + 1;
        if (forward && prevKeys.current.size) {
          let n = 0;
          keys.forEach((node, k) => {
            if (!prevKeys.current.has(k)) {
              node.classList.add("unbottle-new");
              (node as HTMLElement).style.animationDelay = `${Math.min(n++ * 60, 600)}ms`;
            }
          });
        } else {
          el.classList.add("unbottle-fade");
        }
        prevKeys.current = new Set(keys.keys());
        prevStep.current = i;
      })
      .catch((e) => live && setErr(String(e?.message ?? e)));
    if (follow && (step.filePath || step.sectionKey)) onFocus({ sectionKey: step.sectionKey, filePath: step.filePath, line: step.line });
    return () => {
      live = false;
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [i, steps]);

  useEffect(() => {
    if (!playing) return;
    if (i >= steps.length - 1) {
      setPlaying(false);
      return;
    }
    const t = setTimeout(() => setI((x) => x + 1), (steps[i]?.duration ?? 3) * 1000);
    return () => clearTimeout(t);
  }, [playing, i, steps]);

  const step = steps[i];
  return (
    <div className="diagram">
      <div className="diagram-canvas" ref={host} />
      {err && <pre className="error">{err}</pre>}
      <div className="diagram-caption">
        <strong>{step?.title}</strong>
        {step?.caption && <span> — {step.caption}</span>}
      </div>
      <div className="diagram-controls">
        <button onClick={() => setI(Math.max(0, i - 1))} disabled={i === 0}>
          ←
        </button>
        <button
          onClick={() => {
            if (i >= steps.length - 1) {
              prevStep.current = -1;
              prevKeys.current = new Set();
              setI(0);
            }
            setPlaying(!playing);
          }}
        >
          {playing ? "❚❚" : "▶"}
        </button>
        <button onClick={() => setI(Math.min(steps.length - 1, i + 1))} disabled={i >= steps.length - 1}>
          →
        </button>
        <div className="steps-dots">
          {steps.map((s, j) => (
            <button key={j} className={`dot ${j === i ? "active" : ""}`} title={s.title} onClick={() => setI(j)} />
          ))}
        </div>
        <span className="muted small">
          {i + 1}/{steps.length}
        </span>
      </div>
    </div>
  );
}
