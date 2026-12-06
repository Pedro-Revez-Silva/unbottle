import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useEffect, useId, useRef, useState, type ReactNode } from "react";
import { api, type Media, type MediaList } from "../lib/api";
import { chapterLink, placedCount, placedInOverview, stepLink, withPlacement, type CodeShown, type CodeTarget } from "../lib/evidence";
import { clock } from "../lib/util";
import { CompareSlider } from "./CompareSlider";
import { DiagramPlayer } from "./DiagramPlayer";
import { VideoPlayer } from "./VideoPlayer";

export type EvidenceCheck = "current" | "confirming" | "checking" | "failed";

const EVIDENCE_ROW = "overview-evidence-row";
const EVIDENCE_TOGGLE = "overview-evidence-toggle";

type Props = {
  prId: number;
  media: Media[];
  canPlace: boolean;
  check: EvidenceCheck;
  open: boolean;
  shown: () => CodeShown;
  onGo: (target: CodeTarget) => void;
};

export function EvidenceToggle({ media, check, open, onToggle }: { media: Media[]; check: EvidenceCheck; open: boolean; onToggle: () => void }) {
  const placed = placedInOverview(media);
  if (!placed.length || check === "confirming") return null;
  const changed = placed.some((m) => m.stale);
  const count = placedCount(placed);
  return (
    <button
      id={EVIDENCE_TOGGLE}
      className={`link small evidence-toggle ${changed ? "warn" : ""}`}
      aria-label={changed ? `${count}, changed since attached` : count}
      aria-expanded={open}
      aria-controls={EVIDENCE_ROW}
      onClick={onToggle}
    >
      {changed && <span aria-hidden>⚠</span>}
      {count}
    </button>
  );
}

export function OverviewEvidence({ prId, media, canPlace, check, open, shown, onGo }: Props) {
  const placed = placedInOverview(media);
  if (!placed.length || check === "confirming") return null;
  return (
    <div className={`overview-evidence ${open ? "open" : ""}`}>
      {check !== "current" && (
        <p className="muted small" role="status">
          {check === "checking" ? "Checking for code changes since the latest push…" : "Couldn't check for code changes since the latest push. Refresh to try again."}
        </p>
      )}
      <div id={EVIDENCE_ROW} className="evidence-row">
        {placed.map((m) => (
          <EvidenceFigure key={m.id} prId={prId} media={m} canRemove={canPlace} othersPlaced={placed.length > 1}>
            {m.kind === "compare" && <CompareSlider media={m} loading="lazy" />}
            {m.kind === "diagram" && <PlacedDiagram media={m} shown={shown} onGo={onGo} />}
            {m.kind === "video" && <PlacedVideo media={m} shown={shown} onGo={onGo} />}
          </EvidenceFigure>
        ))}
      </div>
    </div>
  );
}

function useSeen() {
  const holder = useRef<HTMLDivElement>(null);
  const [seen, setSeen] = useState(false);
  useEffect(() => {
    const el = holder.current;
    if (seen || !el) return;
    const io = new IntersectionObserver((entries) => entries.some((e) => e.isIntersecting) && setSeen(true), { rootMargin: "200px" });
    io.observe(el);
    return () => io.disconnect();
  }, [seen]);
  return { holder, seen };
}

type PlacedProps = { media: Media; shown: () => CodeShown; onGo: (target: CodeTarget) => void };

function PlacedVideo({ media, shown, onGo }: PlacedProps) {
  const { holder, seen } = useSeen();
  const chapters = media.chapters.length;
  if (!seen)
    return (
      <div ref={holder} className="video video-waiting">
        <div className="video-frame" />
        <p className="muted small">
          {[media.duration > 0 && clock(media.duration), chapters > 0 && `${chapters} ${chapters === 1 ? "chapter" : "chapters"}`].filter(Boolean).join(" · ")}
        </p>
      </div>
    );
  return (
    <VideoPlayer
      media={media}
      follow={false}
      onFocus={() => {}}
      preload="none"
      transcript={false}
      chapterLink={(i) => <StepLinkLine link={chapterLink(media, i, shown())} onGo={onGo} />}
    />
  );
}

function PlacedDiagram({ media, shown, onGo }: PlacedProps) {
  const { holder, seen } = useSeen();
  const steps = media.diagram?.steps ?? [];
  if (!seen)
    return (
      <div ref={holder} className="diagram diagram-waiting">
        <div className="diagram-canvas" />
        <p className="muted small">{`${steps.length} ${steps.length === 1 ? "step" : "steps"}`}</p>
      </div>
    );
  return (
    <DiagramPlayer
      steps={steps}
      follow={false}
      onFocus={() => {}}
      stepLink={(i) => <StepLinkLine link={stepLink(media, i, shown())} onGo={onGo} />}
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

function focusAfterRemoval(othersPlaced: boolean) {
  const toggle = document.getElementById(EVIDENCE_TOGGLE);
  const target = othersPlaced && toggle?.getClientRects().length ? toggle : document.getElementById("overview-title");
  target?.focus();
}

function EvidenceFigure({ prId, media, canRemove, othersPlaced, children }: { prId: number; media: Media; canRemove: boolean; othersPlaced: boolean; children: ReactNode }) {
  const qc = useQueryClient();
  const titleId = useId();
  const figure = useRef<HTMLElement>(null);
  const [large, setLarge] = useState(false);
  const remove = useMutation({
    mutationFn: () => api.unplaceMedia(media.id),
    onSuccess: () => {
      const focused = document.activeElement;
      if (!focused || focused === document.body || figure.current?.contains(focused)) focusAfterRemoval(othersPlaced);
      qc.setQueryData<MediaList>(["media", prId], (list) => withPlacement(list, media.id, undefined));
      return qc.invalidateQueries({ queryKey: ["media", prId] });
    },
  });
  return (
    <figure ref={figure} className={`evidence ${large ? "large" : ""}`} aria-labelledby={titleId}>
      {children}
      <figcaption>
        <strong id={titleId}>{media.title}</strong>
        {media.stale && (
          <p className="evidence-warning warn small">
            Changed since attached: {media.staleFiles?.slice(0, 3).join(", ")}
            {(media.staleFiles?.length ?? 0) > 3 && ` +${media.staleFiles!.length - 3} more`}
          </p>
        )}
        <span className="evidence-actions">
          <button className="link small" aria-describedby={titleId} onClick={() => setLarge(!large)}>
            {large ? "Reduce" : "Enlarge"}
          </button>
          {canRemove && (
            <button className="link small" aria-describedby={titleId} aria-disabled={remove.isPending} onClick={() => remove.isPending || remove.mutate()}>
              {remove.isPending ? "Removing…" : "Remove from Overview"}
            </button>
          )}
        </span>
        {remove.error && (
          <span className="warn small" role="alert">
            Couldn't remove it from the Overview: {remove.error.message}
          </span>
        )}
      </figcaption>
    </figure>
  );
}
