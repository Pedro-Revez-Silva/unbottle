import { useMutation, useQueryClient } from "@tanstack/react-query";
import { forwardRef, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { api, type PR } from "../lib/api";
import { markdown } from "../lib/markdown";
import { useEvent } from "../lib/util";

type TitleAndDescription = { title: string; body: string };

export function useDescriptionDraft(prId: number) {
  const qc = useQueryClient();
  const [draft, setDraft] = useState<TitleAndDescription | null>(null);
  const save = useMutation({
    mutationFn: (v: TitleAndDescription) => api.updatePR(prId, v),
    onSuccess: (_, submitted) => {
      setDraft((current) => (current === submitted ? null : current));
      qc.invalidateQueries({ queryKey: ["pr", prId] });
    },
  });
  return { draft, setDraft, save };
}

type Props = { pr: PR; canEdit: boolean; description: ReturnType<typeof useDescriptionDraft> };

export const OverviewCard = forwardRef<HTMLElement, Props>(function OverviewCard({ pr, canEdit, description }, ref) {
  const { save, setDraft } = description;
  const draft = canEdit ? description.draft : null;
  const [expanded, setExpanded] = useState(false);
  const heading = useRef<HTMLHeadingElement>(null);
  const editButton = useRef<HTMLButtonElement>(null);
  const open = () => setDraft({ title: pr.title, body: pr.body });
  const cancel = () => {
    setDraft(null);
    save.reset();
  };
  const editing = draft !== null;
  const wasEditing = useRef(editing);
  useEffect(() => {
    if (wasEditing.current && !editing && (document.activeElement === document.body || !document.activeElement)) editButton.current?.focus();
    wasEditing.current = editing;
  }, [editing]);

  return (
    <section ref={ref} className="overview-card" aria-labelledby="overview-title" tabIndex={-1}>
      <div className="section-title">
        <span className="section-num overview-mark" aria-hidden>
          ¶
        </span>
        <h2 id="overview-title" ref={heading} tabIndex={-1}>
          Overview
        </h2>
        <span className="spacer" />
        {canEdit && !editing && (
          <button ref={editButton} className="link" aria-label="Edit title and description" onClick={open}>
            Edit
          </button>
        )}
      </div>
      {draft ? (
        <div className="overview-form">
          <input className="title-input" aria-label="Title" autoFocus value={draft.title} onChange={(e) => setDraft({ ...draft, title: e.target.value })} />
          <textarea rows={12} aria-label="Description (Markdown)" value={draft.body} onChange={(e) => setDraft({ ...draft, body: e.target.value })} />
          <div className="row-end">
            {save.error && (
              <span className="field-error spacer-right" role="alert">
                Couldn't save: {save.error.message}
              </span>
            )}
            <button onClick={cancel}>Cancel</button>
            <button className="primary" onClick={() => save.mutate(draft)} disabled={save.isPending || !draft.title.trim()}>
              {save.isPending ? "Saving…" : "Save"}
            </button>
          </div>
        </div>
      ) : pr.body ? (
        <ClampedDescription
          key={pr.body}
          body={pr.body}
          expanded={expanded}
          setExpanded={setExpanded}
          onToggleRemoved={() => heading.current?.focus({ preventScroll: true })}
        />
      ) : canEdit ? (
        <button className="link overview-prompt" onClick={open}>
          Add a description: why does this change exist?
        </button>
      ) : (
        <p className="muted overview-empty">No description.</p>
      )}
    </section>
  );
});

const CLIPPED = "data-clipped";
const CLAMP_SHARE_OF_VIEWPORT = 0.33;

function concealBelow(container: Element, visibleBottom: number) {
  for (const el of container.children) {
    const box = el.getBoundingClientRect();
    if (box.top >= visibleBottom - 1) {
      el.setAttribute("inert", "");
      el.setAttribute(CLIPPED, "");
    } else if (box.bottom > visibleBottom + 1) concealBelow(el, visibleBottom);
  }
}

function revealAll(container: Element) {
  for (const el of container.querySelectorAll(`[${CLIPPED}]`)) {
    el.removeAttribute("inert");
    el.removeAttribute(CLIPPED);
  }
}

function ClampedDescription({
  body,
  expanded,
  setExpanded,
  onToggleRemoved,
}: {
  body: string;
  expanded: boolean;
  setExpanded: (expanded: boolean) => void;
  onToggleRemoved: () => void;
}) {
  const html = useMemo(() => markdown(body), [body]);
  const [overflows, setOverflows] = useState(false);
  const box = useRef<HTMLDivElement>(null);
  const text = useRef<HTMLDivElement>(null);
  const toggle = useRef<HTMLButtonElement>(null);
  const toggleRemoved = useEvent(onToggleRemoved);

  useLayoutEffect(() => {
    const b = box.current;
    const t = text.current;
    if (!b || !t) return;
    const measure = () => {
      revealAll(t);
      const overflowing = t.offsetHeight > (expanded ? window.innerHeight * CLAMP_SHARE_OF_VIEWPORT : b.clientHeight) + 1;
      if (!overflowing && toggle.current && toggle.current === document.activeElement) toggleRemoved();
      setOverflows(overflowing);
      if (!expanded) concealBelow(t, b.getBoundingClientRect().bottom);
    };
    measure();
    const ro = new ResizeObserver(measure);
    ro.observe(b);
    ro.observe(t);
    window.addEventListener("resize", measure);
    return () => {
      ro.disconnect();
      window.removeEventListener("resize", measure);
    };
  }, [html, expanded, toggleRemoved]);

  const collapse = () => {
    setExpanded(false);
    requestAnimationFrame(() => toggle.current?.scrollIntoView({ block: "nearest" }));
  };

  return (
    <>
      <div ref={box} id="overview-description" className={`overview-text ${expanded ? "" : "clamped"} ${overflows && !expanded ? "fades" : ""}`}>
        <div ref={text} className="md" dangerouslySetInnerHTML={{ __html: html }} />
      </div>
      {overflows && (
        <button
          ref={toggle}
          className="link small overview-toggle"
          aria-expanded={expanded}
          aria-controls="overview-description"
          onClick={() => (expanded ? collapse() : setExpanded(true))}
        >
          {expanded ? "Collapse description" : "Show full description"}
        </button>
      )}
    </>
  );
}
