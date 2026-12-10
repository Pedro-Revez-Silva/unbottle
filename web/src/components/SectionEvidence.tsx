import { useRef } from "react";
import type { Media, Section } from "../lib/api";
import { placedCount, type CodeShown, type CodeTarget, type FollowAlong } from "../lib/evidence";
import { CompareSlider } from "./CompareSlider";
import { Icon, MEDIA_ICON } from "./Icons";
import { EvidenceCheckNote, EvidenceFigure, PlacedDiagram, type EvidenceCheck } from "./OverviewEvidence";

type Props = {
  prId: number;
  section: Section;
  media: Media[];
  canPlace: boolean;
  check: EvidenceCheck;
  open: boolean;
  onOpen: (open: boolean) => void;
  shown: () => CodeShown;
  onGo: (target: CodeTarget) => void;
  follow?: FollowAlong;
};

const SUMMARY_NOUN: Partial<Record<Media["kind"], string>> = { compare: "Before/after", diagram: "Diagram" };

function focusSectionHeading(sectionKey: string) {
  const heading = document.getElementById(`section-${sectionKey}`)?.querySelector<HTMLElement>("h2");
  if (!heading) return;
  heading.tabIndex = -1;
  heading.focus({ preventScroll: true });
}

export function SectionEvidence({ prId, section, media, canPlace, check, open, onOpen, shown, onGo, follow }: Props) {
  const details = useRef<HTMLDetailsElement>(null);
  const changed = media.some((m) => m.stale);
  const summary = media.length === 1 ? `${SUMMARY_NOUN[media[0].kind]}: ${media[0].title}` : placedCount(media);
  return (
    <details ref={details} className="section-evidence" open={open} onToggle={(e) => e.currentTarget.open !== open && onOpen(e.currentTarget.open)}>
      <summary className={changed ? "warn" : undefined}>
        <span className="section-evidence-tile">
          <Icon name={MEDIA_ICON[media[0].kind]} size={16} />
        </span>
        <span className="section-evidence-name">
          {summary}
          {changed && " · changed since attached"}
        </span>
        <Icon name="chevron-right" size={16} />
      </summary>
      {open && (
        <div className="overview-evidence">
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
                        focusAfter: () => (media.length > 1 ? details.current?.querySelector("summary")?.focus() : focusSectionHeading(section.key)),
                      }
                    : undefined
                }
              >
                {m.kind === "diagram" ? <PlacedDiagram media={m} shown={shown} onGo={onGo} within={section} follow={follow} from={`section:${section.key}`} /> : <CompareSlider media={m} />}
              </EvidenceFigure>
            ))}
          </div>
        </div>
      )}
    </details>
  );
}
