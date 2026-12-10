import { useEffect, useRef, useState } from "react";
import type { Media, Section } from "../lib/api";
import type { FollowAt } from "../lib/evidence";
import { clock, useEvent } from "../lib/util";
import { DiagramPlayer } from "./DiagramPlayer";
import type { Focus } from "./DiffView";
import { Icon, MEDIA_ICON } from "./Icons";
import { VideoPlayer, type VideoAt } from "./VideoPlayer";

const SETTLE_FRAMES = 3;

type Anchor = { sectionKey?: string; filePath?: string; line?: number };

function followingText(anchor: Anchor | undefined, noun: "step" | "chapter", sections: Section[]) {
  if (anchor?.filePath) return `Following ${anchor.filePath}${anchor.line ? `:${anchor.line}` : ""}`;
  if (anchor?.sectionKey) return `Following “${sections.find((s) => s.key === anchor.sectionKey)?.title ?? "a section no longer shown"}”`;
  return `This ${noun} has no linked code.`;
}

export function FollowStage({ media, at, diffKey, sections, inert, onFocus, onExit }: { media: Media; at: FollowAt; diffKey?: string; sections: Section[]; inert?: boolean; onFocus: (f: Focus) => void; onExit: () => void }) {
  const title = useRef<HTMLHeadingElement>(null);
  const box = useRef<HTMLElement>(null);
  const [start] = useState(() => ({ sec: at.sec ?? 0, nonce: 1 }));
  const [step, setStep] = useState(at.step ?? 0);
  const [time, setTime] = useState<VideoAt>({ sec: at.sec ?? 0, chapter: -1 });
  const settled = useRef(false);
  const waiting = useRef<Focus | null>(null);
  const lastFocus = useRef<Focus | null>(null);
  const lastSentKey = useRef<string | undefined>(undefined);
  const liveDiffKey = useRef(diffKey);
  liveDiffKey.current = diffKey;
  const send = useEvent(onFocus);

  useEffect(() => title.current?.focus({ preventScroll: true }), []);

  useEffect(() => {
    let left = SETTLE_FRAMES;
    let frame = requestAnimationFrame(function tick() {
      if (--left > 0) {
        frame = requestAnimationFrame(tick);
        return;
      }
      settled.current = true;
      if (waiting.current) {
        lastSentKey.current = liveDiffKey.current;
        send(waiting.current);
      }
      waiting.current = null;
    });
    return () => cancelAnimationFrame(frame);
  }, [send]);

  useEffect(() => {
    if (!diffKey || !lastFocus.current || lastSentKey.current === diffKey) return;
    const frame = requestAnimationFrame(() => {
      if (!lastFocus.current || lastSentKey.current === diffKey) return;
      lastSentKey.current = diffKey;
      send(lastFocus.current);
    });
    return () => cancelAnimationFrame(frame);
  }, [diffKey, send]);

  const jump = useEvent((f: Focus) => {
    if (!f.filePath && !f.sectionKey) return;
    lastFocus.current = f;
    if (settled.current) {
      lastSentKey.current = liveDiffKey.current;
      onFocus(f);
    } else waiting.current = f;
  });

  const steps = media.diagram?.steps ?? [];
  const diagram = media.kind === "diagram";
  const here = diagram ? step : time.chapter;
  useEffect(() => {
    box.current?.querySelector(".stage-body [aria-current]")?.scrollIntoView({ block: "nearest", inline: "nearest" });
  }, [here]);

  const anchor = diagram ? steps[step] : media.chapters[time.chapter];
  const position = diagram ? `Step ${Math.min(step, steps.length - 1) + 1} of ${steps.length}` : time.chapter >= 0 ? `Chapter ${time.chapter + 1} of ${media.chapters.length} · ${clock(time.sec)}` : clock(time.sec);
  return (
    <section className="stage" aria-label={`Follow along: ${media.title}`} ref={box} inert={inert || undefined}>
      <header className="stage-head">
        <Icon name={MEDIA_ICON[media.kind]} size={15} />
        <h2 className="stage-title" tabIndex={-1} ref={title} title={media.title}>
          {media.title}
        </h2>
        <span className="pill stage-pos">{position}</span>
        <button className="small stage-exit" aria-label="Exit follow-along" title="Exit follow-along (Esc)" onClick={onExit}>
          <Icon name="x" size={14} />
          Exit<span className="stage-exit-more"> follow-along</span>
        </button>
      </header>
      <div className="stage-body">
        {diagram ? (
          <DiagramPlayer steps={steps} follow onFocus={jump} variant="stage" initialStep={at.step} onStep={setStep} />
        ) : (
          <VideoPlayer media={media} follow onFocus={jump} seekTo={start} variant="stage" onTime={setTime} />
        )}
      </div>
      <p className="stage-following muted small" role="status">
        {followingText(anchor, diagram ? "step" : "chapter", sections)}
      </p>
    </section>
  );
}
