import DOMPurify from "dompurify";
import { useEffect, useRef, useState, type ReactNode } from "react";
import type { DiagramStep } from "../lib/api";
import type { Focus } from "./DiffView";
import "./media.css";

// Mermaid is large; load it only when a diagram is shown.
// Mermaid 12 defaults every diagram to the ELK layout, a further ~1.5 MB download and a
// slower layout pass. Default to dagre (Mermaid's classic layout); a diagram can still ask
// for ELK with %%{init: {"layout": "elk"}}%% or frontmatter, which loads it on demand.
let mermaidP: Promise<typeof import("mermaid").default> | null = null;
function loadMermaid() {
  mermaidP ??= import("mermaid")
    .then((m) => {
      m.default.initialize({
        startOnLoad: false,
        theme: "dark",
        securityLevel: "strict",
        fontFamily: "inherit",
        layout: "dagre",
        htmlLabels: false,
        flowchart: { htmlLabels: false },
      });
      return m.default;
    })
    .catch((err) => {
      // Never cache a failed dynamic import for the lifetime of the tab.
      mermaidP = null;
      throw err;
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
  stepLink,
}: {
  steps: DiagramStep[];
  onFocus: (f: Focus) => void;
  follow: boolean;
  stepLink?: (step: number) => ReactNode;
}) {
  const [i, setI] = useState(0);
  const [playing, setPlaying] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const [rendered, setRendered] = useState(false);
  const host = useRef<HTMLDivElement>(null);
  const prevKeys = useRef<Set<string>>(new Set());
  const prevStep = useRef(-1);

  useEffect(() => {
    let live = true;
    const step = steps[i];
    if (!step) return;
    const id = `unbottle-d${++renderSeq}`;
    loadMermaid()
      .then((mermaid) => mermaid.render(id, step.source))
      .then(({ svg }) => {
        if (!live || !host.current) return;
        host.current.innerHTML = DOMPurify.sanitize(svg, {
          USE_PROFILES: { svg: true, svgFilters: true, html: true },
          ADD_TAGS: ["foreignObject"],
          FORBID_TAGS: ["script", "iframe", "object", "embed"],
          FORBID_ATTR: ["onerror", "onload", "onclick"],
        });
        setErr(null);
        setRendered(true);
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
      .catch((e) => {
        // Mermaid leaves its "Syntax error" graphic in <body> when a render fails.
        document.getElementById(`d${id}`)?.remove();
        if (!live) return;
        // Never leave the previous step's picture under this step's caption.
        if (host.current) host.current.innerHTML = "";
        prevKeys.current = new Set();
        prevStep.current = -1;
        setRendered(true);
        setErr(String(e?.message ?? e));
      });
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

  if (!steps.length) return <p className="muted small">This diagram has no steps.</p>;
  if (i >= steps.length) setI(steps.length - 1);

  const step = steps[i];
  const last = steps.length - 1;
  return (
    <div className="diagram">
      <div className={`diagram-canvas ${err ? "failed" : ""}`} ref={host} aria-busy={!rendered} />
      {!rendered && <p className="muted small diagram-loading">Loading diagram…</p>}
      {err && (
        <div className="diagram-error" role="alert">
          <strong>Step {i + 1} can't be drawn.</strong> Mermaid reported:
          <pre>{err}</pre>
        </div>
      )}
      <div className="diagram-caption" aria-live="polite">
        <strong>{step?.title}</strong>
        {step?.caption && <span> — {step.caption}</span>}
      </div>
      {stepLink?.(i)}
      <div className="diagram-controls">
        <button onClick={() => setI(Math.max(0, i - 1))} disabled={i === 0} aria-label="Previous step" title="Previous step">
          ←
        </button>
        <button
          aria-label={playing ? "Pause" : i >= last ? "Replay from the start" : "Play"}
          title={playing ? "Pause" : i >= last ? "Replay from the start" : "Play"}
          onClick={() => {
            if (i >= last) {
              prevStep.current = -1;
              prevKeys.current = new Set();
              setI(0);
            }
            setPlaying(!playing);
          }}
        >
          {playing ? "❚❚" : "▶"}
        </button>
        <button onClick={() => setI(Math.min(last, i + 1))} disabled={i >= last} aria-label="Next step" title="Next step">
          →
        </button>
        <div className="steps-dots">
          {steps.map((s, j) => (
            <button
              key={j}
              className={`dot ${j === i ? "active" : ""}`}
              title={s.title}
              aria-label={`Step ${j + 1}: ${s.title}`}
              aria-current={j === i ? "step" : undefined}
              onClick={() => setI(j)}
            />
          ))}
        </div>
        <span className="muted small">
          {i + 1}/{steps.length}
        </span>
      </div>
    </div>
  );
}
