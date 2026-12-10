import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useEffect, useId, useRef, useState, type ReactNode } from "react";
import { api, type Media, type MediaList, type Section, type SectionPlacement } from "../lib/api";
import { canFollow, chapterLink, followKey, placedInOverview, stepLink, withPlacement, withSectionPlacement, type CodeShown, type CodeTarget, type FollowAlong } from "../lib/evidence";
import { clock } from "../lib/util";
import { CompareSlider } from "./CompareSlider";
import { DiagramPlayer } from "./DiagramPlayer";
import { StagedNote } from "./follow";
import { Icon, MEDIA_ICON } from "./Icons";
import { VideoPlayer } from "./VideoPlayer";

export type EvidenceCheck = "current" | "confirming" | "checking" | "failed";

type Props = {
  prId: number;
  media: Media[];
  canPlace: boolean;
  check: EvidenceCheck;
  shown: () => CodeShown;
  onGo: (target: CodeTarget) => void;
  follow?: FollowAlong;
};

const KIND_BADGE: Record<string, string> = {
  compare: "Compare",
  diagram: "Diagram",
  video: "Video",
};

export function OverviewEvidence({ prId, media, canPlace, check, shown, onGo, follow }: Props) {
  const placed = placedInOverview(media);
  const rowRef = useRef<HTMLDivElement>(null);
  const navRef = useRef<HTMLDivElement>(null);
  const [activeIndex, setActiveIndex] = useState(0);
  const heading = useRef<number | null>(null);
  const letGo = () => {
    heading.current = null;
  };

  useEffect(() => {
    if (activeIndex >= placed.length && placed.length > 0) setActiveIndex(placed.length - 1);
  }, [activeIndex, placed.length]);

  useEffect(() => {
    const nav = navRef.current;
    const pill = nav?.children.item(activeIndex) as HTMLElement | null | undefined;
    if (nav && pill) nav.scrollTo({ left: pill.offsetLeft - (nav.clientWidth - pill.offsetWidth) / 2 });
  }, [activeIndex]);

  if (!placed.length || check === "confirming") return null;

  const jumpTo = (index: number) => {
    const clamped = Math.max(0, Math.min(index, placed.length - 1));
    setActiveIndex(clamped);
    const row = rowRef.current;
    const card = row?.children.item(clamped) as HTMLElement | null | undefined;
    if (!row || !card) return;
    heading.current = Math.abs(card.offsetLeft - row.offsetLeft - row.scrollLeft) < 2 ? null : clamped;
    card.scrollIntoView({ behavior: "smooth", block: "nearest", inline: "start" });
  };

  return (
    <div className="overview-evidence">
      <EvidenceCheckNote check={check} />
      {placed.length > 1 && (
        <div className="evidence-bar" role="group" aria-label="Attached evidence">
          <div className="evidence-nav" ref={navRef}>
            {placed.map((m, idx) => (
              <button
                key={m.id}
                type="button"
                className={`evidence-pill ${idx === activeIndex ? "active" : ""}`}
                aria-pressed={idx === activeIndex}
                onClick={() => jumpTo(idx)}
              >
                <span className="evidence-pill-kind">
                  <Icon name={MEDIA_ICON[m.kind]} size={13} />
                  <span className="sr-only">{KIND_BADGE[m.kind] ?? m.kind}</span>
                </span>
                <span className="evidence-pill-title">{m.title}</span>
              </button>
            ))}
          </div>
          <div className="evidence-stepper">
            <button type="button" className="ghost small icon" aria-label="Previous item" disabled={activeIndex === 0} onClick={() => jumpTo(activeIndex - 1)}>
              <Icon name="arrow-left" size={14} />
            </button>
            <span className="muted small evidence-counter">
              {activeIndex + 1} / {placed.length}
            </span>
            <button type="button" className="ghost small icon" aria-label="Next item" disabled={activeIndex >= placed.length - 1} onClick={() => jumpTo(activeIndex + 1)}>
              <Icon name="arrow-right" size={14} />
            </button>
          </div>
        </div>
      )}
      <div
        ref={rowRef}
        className="evidence-row"
        onWheel={letGo}
        onTouchStart={letGo}
        onPointerDown={letGo}
        onFocus={letGo}
        onScroll={(e) => {
          const el = e.currentTarget;
          const left = el.scrollLeft;
          let best = 0;
          let dist = Infinity;
          for (let idx = 0; idx < el.children.length; idx++) {
            const child = el.children[idx] as HTMLElement;
            const d = Math.abs(child.offsetLeft - el.offsetLeft - left);
            if (d < dist) {
              dist = d;
              best = idx;
            }
          }
          if (heading.current !== null && (best !== heading.current || dist >= 2)) return;
          heading.current = null;
          if (best !== activeIndex) setActiveIndex(best);
        }}
      >
        {placed.map((m) => (
          <EvidenceFigure key={m.id} prId={prId} media={m} removal={canPlace ? { from: "overview", focusAfter: focusAfterRemoval } : undefined}>
            {m.kind === "compare" && <CompareSlider media={m} loading="lazy" />}
            {m.kind === "diagram" && <PlacedDiagram media={m} shown={shown} onGo={onGo} follow={follow} from="overview" />}
            {m.kind === "video" && <PlacedVideo media={m} shown={shown} onGo={onGo} follow={follow} from="overview" />}
          </EvidenceFigure>
        ))}
      </div>
    </div>
  );
}

export function EvidenceCheckNote({ check }: { check: EvidenceCheck }) {
  if (check === "current") return null;
  return (
    <p className="muted small evidence-check" role="status">
      {check === "checking" && <span className="spinner" aria-hidden />}
      {check === "checking" ? "Checking for code changes since the latest push…" : "Couldn't check for code changes since the latest push. Refresh to try again."}
    </p>
  );
}

function useSeen() {
  const holder = useRef<HTMLDivElement>(null);
  const [seen, setSeen] = useState(false);
  useEffect(() => {
    const el = holder.current;
    if (seen || !el) return;
    const row = el.closest(".evidence-row");
    const root = row ?? el.closest(".diff-scroll");
    const io = new IntersectionObserver((entries) => entries.some((e) => e.isIntersecting) && setSeen(true), {
      root: root instanceof Element ? root : null,
      rootMargin: row ? "400px 4000px" : "400px 200px",
    });
    io.observe(el);
    return () => io.disconnect();
  }, [seen]);
  return { holder, seen };
}

type PlacedProps = { media: Media; shown: () => CodeShown; onGo: (target: CodeTarget) => void; follow?: FollowAlong; from: string };
type PlacedDiagramProps = PlacedProps & { within?: Section };

function PlacedVideo({ media, shown, onGo, follow, from }: PlacedProps) {
  const { holder, seen } = useSeen();
  const chapters = media.chapters.length;
  if (!seen)
    return (
      <div ref={holder} className="video video-waiting">
        <div className="video-well">
          <div className="video-frame" />
        </div>
        <p className="muted small">
          {[media.duration > 0 && clock(media.duration), chapters > 0 && `${chapters} ${chapters === 1 ? "chapter" : "chapters"}`].filter(Boolean).join(" · ")}
        </p>
      </div>
    );
  if (follow?.staged === media.id) return <StagedNote onExit={follow.exit} />;
  return (
    <VideoPlayer
      media={media}
      follow={false}
      onFocus={() => {}}
      variant="inline"
      followId={followKey(media, from)}
      onFollowAlong={follow && canFollow(media) ? (at) => follow.start(media, at, from) : undefined}
      chapterLink={(i) => <StepLinkLine link={chapterLink(media, i, shown())} onGo={onGo} />}
    />
  );
}

export function PlacedDiagram({ media, shown, onGo, within, follow, from }: PlacedDiagramProps) {
  const { holder, seen } = useSeen();
  const step = useRef(0);
  const steps = media.diagram?.steps ?? [];
  if (!seen)
    return (
      <div ref={holder} className="diagram diagram-waiting">
        <div className="diagram-canvas" />
        <p className="muted small">{`${steps.length} ${steps.length === 1 ? "step" : "steps"}`}</p>
      </div>
    );
  if (follow?.staged === media.id) return <StagedNote onExit={follow.exit} />;
  return (
    <DiagramPlayer
      steps={steps}
      follow={false}
      onFocus={() => {}}
      variant="inline"
      initialStep={step.current}
      onStep={(i) => (step.current = i)}
      followId={followKey(media, from)}
      onFollowAlong={follow && canFollow(media) ? (at) => follow.start(media, at, from) : undefined}
      stepLink={(i) => <StepLinkLine link={stepLink(media, i, shown(), within)} onGo={onGo} />}
    />
  );
}

function StepLinkLine({ link, onGo }: { link: ReturnType<typeof stepLink>; onGo: (target: CodeTarget) => void }) {
  if (link.kind === "none") return null;
  if (link.kind === "go")
    return (
      <p className="diagram-link small">
        <button className="link small" onClick={() => onGo(link.target)}>
          {link.label}
        </button>
      </p>
    );
  return (
    <p className="diagram-link muted small">
      {link.reason}
      {link.file && (
        <>
          {" "}
          <button className="link small" onClick={() => onGo(link.file!.target)}>
            {link.file.label}
          </button>
        </>
      )}
    </p>
  );
}

function focusAfterRemoval() {
  document.getElementById("overview-title")?.focus();
}

export type Removal = ({ from: "overview" } | { from: "section"; seen: SectionPlacement }) & { focusAfter: () => void };

const REMOVAL_NAME = { overview: "the Overview", section: "this section" } as const;

function unplace(id: number, removal: Removal) {
  return removal.from === "overview" ? api.unplaceMedia(id) : api.unplaceFromSection(id, removal.seen);
}

function withoutPlacement(list: MediaList | undefined, id: number, removal: Removal) {
  return removal.from === "overview" ? withPlacement(list, id, undefined) : withSectionPlacement(list, id, undefined);
}

export function EvidenceFigure({ prId, media, removal, children }: { prId: number; media: Media; removal?: Removal; children: ReactNode }) {
  const qc = useQueryClient();
  const titleId = useId();
  const figure = useRef<HTMLElement>(null);
  const [large, setLarge] = useState(false);
  const remove = useMutation({
    mutationFn: (r: Removal) => unplace(media.id, r),
    onSuccess: (_, r) => {
      const focused = document.activeElement;
      if (!focused || focused === document.body || figure.current?.contains(focused)) r.focusAfter();
      qc.setQueryData<MediaList>(["media", prId], (list) => withoutPlacement(list, media.id, r));
      return qc.invalidateQueries({ queryKey: ["media", prId] });
    },
    onError: (_, r) => r.from === "section" && qc.invalidateQueries({ queryKey: ["media", prId] }),
  });
  return (
    <figure ref={figure} className={`evidence ${large ? "large" : ""}`} aria-labelledby={titleId}>
      <div className={`evidence-stage stage-${media.kind}`}>{children}</div>
      <figcaption>
        <strong id={titleId}>{media.title}</strong>
        {media.stale && (
          <p className="evidence-warning warn small">
            <Icon name="triangle-alert" size={13} />
            <span>
              Changed since attached: {media.staleFiles?.slice(0, 3).join(", ")}
              {(media.staleFiles?.length ?? 0) > 3 && ` +${media.staleFiles!.length - 3} more`}
            </span>
          </p>
        )}
        <span className="evidence-actions">
          <button className="link small" aria-describedby={titleId} onClick={() => setLarge(!large)}>
            <Icon name={large ? "minimize-2" : "maximize-2"} size={13} />
            {large ? "Reduce" : "Enlarge"}
          </button>
          {removal && (
            <button className="link small evidence-remove" aria-describedby={titleId} aria-disabled={remove.isPending} onClick={() => remove.isPending || remove.mutate(removal)}>
              {remove.isPending ? "Removing…" : removal.from === "overview" ? "Remove from Overview" : "Remove from section"}
            </button>
          )}
        </span>
        {removal && remove.error && (
          <span className="warn small" role="alert">
            Couldn't remove it from {REMOVAL_NAME[removal.from]}: {remove.error.message}
          </span>
        )}
      </figcaption>
    </figure>
  );
}
