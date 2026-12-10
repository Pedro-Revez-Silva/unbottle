import DOMPurify from "dompurify";
import { useEffect, useRef, useState, useSyncExternalStore, type ReactNode } from "react";
import type { DiagramStep } from "../lib/api";
import { getTheme, subscribeTheme, type Theme } from "../lib/theme";
import { useEvent } from "../lib/util";
import type { Focus } from "./DiffView";
import { FollowButton, rove, type Variant } from "./follow";
import { Icon } from "./Icons";
import "./media.css";

const WHEEL = ["--syn-keyword", "--syn-string", "--move", "--syn-type", "--syn-constant", "--accent"];

function diagramColors() {
  const tokens = getComputedStyle(document.documentElement);
  const read = (name: string) => tokens.getPropertyValue(name).trim();
  const wheel = (prefix: string, from: number, count: number) => Object.fromEntries(Array.from({ length: count }, (_, i) => [`${prefix}${from + i}`, read(WHEEL[i % WHEEL.length])]));
  const [bg, chrome, node, raised, pressed] = [read("--well"), read("--well"), read("--surface-2"), read("--surface-3"), read("--surface-4")];
  const [fg, muted, line, accent] = [read("--fg"), read("--muted"), read("--line-solid"), read("--accent")];
  return {
    darkMode: false,
    useGradient: false,
    dropShadow: "none",
    fontSize: "14px",
    background: chrome,
    primaryColor: node,
    primaryTextColor: fg,
    primaryBorderColor: muted,
    secondaryColor: raised,
    secondaryTextColor: fg,
    secondaryBorderColor: muted,
    tertiaryColor: chrome,
    tertiaryTextColor: fg,
    tertiaryBorderColor: line,
    lineColor: muted,
    arrowheadColor: muted,
    edgeLabelBackground: bg,
    relationLabelBackground: bg,
    noteBkgColor: raised,
    noteTextColor: fg,
    noteBorderColor: muted,
    sequenceNumberColor: bg,
    activationBkgColor: pressed,
    activationBorderColor: muted,
    rowOdd: node,
    rowEven: chrome,
    altSectionBkgColor: chrome,
    sectionBkgColor: raised,
    excludeBkgColor: node,
    gridColor: line,
    taskBkgColor: pressed,
    taskBorderColor: muted,
    activeTaskBkgColor: pressed,
    activeTaskBorderColor: accent,
    doneTaskBkgColor: node,
    doneTaskBorderColor: line,
    critBkgColor: pressed,
    critBorderColor: read("--warn"),
    todayLineColor: accent,
    vertLineColor: muted,
    taskTextClickableColor: accent,
    scaleLabelColor: bg,
    branchLabelColor: bg,
    commitLabelColor: fg,
    commitLabelBackground: raised,
    pieSectionTextColor: bg,
    pieStrokeColor: bg,
    pieOuterStrokeColor: line,
    quadrantPointFill: accent,
    archEdgeColor: muted,
    archEdgeArrowColor: muted,
    archGroupBorderColor: muted,
    wardleyEvolutionColor: accent,
    xyChart: { backgroundColor: bg, plotColorPalette: WHEEL.map(read).join(",") },
    radar: { graticuleColor: muted },
    cynefin: { cliffColor: muted, complexBg: node, complicatedBg: raised, chaoticBg: node, clearBg: raised, confusionBg: pressed },
    ...wheel("git", 0, 8),
    ...wheel("pie", 1, 12),
    ...wheel("cScale", 0, 12),
  };
}

let mermaidP: Promise<typeof import("mermaid").default> | null = null;
let drawnFor: Theme | null = null;

async function loadMermaid(theme: Theme) {
  mermaidP ??= import("mermaid")
    .then((m) => m.default)
    .catch((err) => {
      mermaidP = null;
      throw err;
    });
  const mermaid = await mermaidP;
  if (drawnFor !== theme) {
    drawnFor = theme;
    mermaid.initialize({
      startOnLoad: false,
      theme: "base",
      themeVariables: diagramColors(),
      securityLevel: "strict",
      fontFamily: "inherit",
      layout: "dagre",
      htmlLabels: false,
      flowchart: { htmlLabels: false, nodeSpacing: 56, rankSpacing: 60, padding: 14 },
    });
  }
  return mermaid;
}

let renderSeq = 0;

function elementKeys(svg: SVGElement): Map<string, Element> {
  const m = new Map<string, Element>();
  svg.querySelectorAll("g.node, g.cluster, g.actor, rect.actor, g.edgePath, path.flowchart-link, g.edgeLabel, .messageLine0, .messageLine1, .messageText, .note, text.actor").forEach((el, i) => {
    const id = el.getAttribute("id") ?? el.getAttribute("data-id") ?? "";
    const key = (id.replace(/^mermaid-\d+-/, "").replace(/-\d+$/, "") || el.tagName + ":" + (el.textContent ?? "").trim() || "i" + i) + "|" + el.getAttribute("class");
    m.set(key, el);
  });
  return m;
}

export function DiagramPlayer({
  steps,
  onFocus,
  follow,
  stepLink,
  variant = "panel",
  initialStep = 0,
  onStep,
  onFollowAlong,
  followId,
}: {
  steps: DiagramStep[];
  onFocus: (f: Focus) => void;
  follow: boolean;
  stepLink?: (step: number) => ReactNode;
  variant?: Variant;
  initialStep?: number;
  onStep?: (step: number) => void;
  onFollowAlong?: (at: { step: number }) => void;
  followId?: string;
}) {
  const theme = useSyncExternalStore(subscribeTheme, getTheme);
  const [i, setI] = useState(initialStep);
  const [playing, setPlaying] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const [rendered, setRendered] = useState(false);
  const host = useRef<HTMLDivElement>(null);
  const prevKeys = useRef<Set<string>>(new Set());
  const prevStep = useRef(-1);
  const reportStep = useEvent((step: number) => void onStep?.(step));

  useEffect(() => {
    let live = true;
    const step = steps[i];
    if (!step) return;
    const id = `unbottle-d${++renderSeq}`;
    loadMermaid(theme)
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
        el.style.removeProperty("max-width");
        el.style.setProperty("--dw", String(el.viewBox.baseVal.width || 480));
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
        document.getElementById(`d${id}`)?.remove();
        if (!live) return;
        if (host.current) host.current.innerHTML = "";
        prevKeys.current = new Set();
        prevStep.current = -1;
        setRendered(true);
        setErr(String(e?.message ?? e));
      });
    return () => {
      live = false;
    };
  }, [i, steps, theme]);

  useEffect(() => {
    const step = steps[i];
    if (follow && step && (step.filePath || step.sectionKey)) onFocus({ sectionKey: step.sectionKey, filePath: step.filePath, line: step.line });
  }, [i, steps]);

  useEffect(() => {
    reportStep(i);
  }, [i, reportStep]);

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
  const staged = variant === "stage";
  const count = (
    <span className="muted small steps-count">
      {i + 1}/{steps.length}
    </span>
  );
  return (
    <div className={`diagram diagram-${variant}`}>
      <div className={`diagram-canvas ${err ? "failed" : ""}`} ref={host} aria-busy={!rendered} />
      {!rendered && <p className="muted small diagram-loading">Loading diagram…</p>}
      {err && (
        <div className="diagram-error" role="alert">
          <p>
            <Icon name="circle-alert" size={14} />
            <span>
              <strong>Step {i + 1} can't be drawn.</strong> Mermaid reported:
            </span>
          </p>
          <pre>{err}</pre>
        </div>
      )}
      <div className={staged ? "sr-only" : "diagram-band"}>
        <div className="diagram-caption" aria-live="polite">
          <strong>{step?.title}</strong>
          {step?.caption && (
            <>
              <span className="caption-dash"> — </span>
              <span className="caption-text">{step.caption}</span>
            </>
          )}
        </div>
        {stepLink?.(i)}
      </div>
      <div className="diagram-controls">
        <button className="ghost small icon" onClick={() => setI(Math.max(0, i - 1))} disabled={i === 0} aria-label="Previous step" title="Previous step">
          <Icon name="arrow-left" size={14} />
        </button>
        <button
          className="ghost small icon"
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
          <Icon name={playing ? "pause" : i >= last ? "rotate-ccw" : "play"} size={14} />
        </button>
        <button className="ghost small icon" onClick={() => setI(Math.min(last, i + 1))} disabled={i >= last} aria-label="Next step" title="Next step">
          <Icon name="arrow-right" size={14} />
        </button>
        {staged ? (
          <span className="spacer" />
        ) : (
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
        )}
        {count}
        {onFollowAlong && <FollowButton id={followId} onClick={() => onFollowAlong({ step: i })} />}
      </div>
      {staged && (
        <ol className="stage-steps" aria-label="Steps" onKeyDown={rove}>
          {steps.map((s, j) => (
            <li key={j} className={j === i ? "active" : ""}>
              <button className="list-button" aria-label={`Step ${j + 1}: ${s.title}`} aria-current={j === i ? "step" : undefined} onClick={() => setI(j)}>
                <span className="stage-step-num" aria-hidden>
                  {j + 1}
                </span>
                <span className="stage-step-text">
                  <span className="stage-step-title">{s.title}</span>
                  {s.caption && <span className="stage-step-caption">{s.caption}</span>}
                </span>
              </button>
            </li>
          ))}
        </ol>
      )}
    </div>
  );
}
