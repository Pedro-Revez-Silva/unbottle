import { useRef } from "react";
import type { Media } from "../lib/api";
import { placedCount } from "../lib/evidence";
import { CompareSlider } from "./CompareSlider";
import { EvidenceCheckNote, EvidenceFigure, type EvidenceCheck } from "./OverviewEvidence";

type Props = {
  prId: number;
  sectionKey: string;
  media: Media[];
  canPlace: boolean;
  check: EvidenceCheck;
  open: boolean;
  onOpen: (open: boolean) => void;
};

function focusSectionHeading(sectionKey: string) {
  const heading = document.getElementById(`section-${sectionKey}`)?.querySelector<HTMLElement>("h2");
  if (!heading) return;
  heading.tabIndex = -1;
  heading.focus({ preventScroll: true });
}

export function SectionEvidence({ prId, sectionKey, media, canPlace, check, open, onOpen }: Props) {
  const details = useRef<HTMLDetailsElement>(null);
  const changed = media.some((m) => m.stale);
  const summary = media.length === 1 ? `Before/after: ${media[0].title}` : placedCount(media);
  return (
    <details ref={details} className="section-evidence" open={open} onToggle={(e) => e.currentTarget.open !== open && onOpen(e.currentTarget.open)}>
      <summary className={changed ? "warn" : undefined}>
        {summary}
        {changed && " · changed since attached"}
      </summary>
      {open && (
        <div className="overview-evidence open">
          <EvidenceCheckNote check={check} />
          <div className="evidence-row">
            {media.map((m) => (
              <EvidenceFigure
                key={m.id}
                prId={prId}
                media={m}
                removal={
                  canPlace
                    ? {
                        from: "section",
                        seen: m.sectionPlacement!,
                        focusAfter: () => (media.length > 1 ? details.current?.querySelector("summary")?.focus() : focusSectionHeading(sectionKey)),
                      }
                    : undefined
                }
              >
                <CompareSlider media={m} />
              </EvidenceFigure>
            ))}
          </div>
        </div>
      )}
    </details>
  );
}
