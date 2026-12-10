import { useMutation, useQueryClient } from "@tanstack/react-query";
import { forwardRef, useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { ApiError, api, type PR } from "../lib/api";
import { markdown } from "../lib/markdown";
import { useEvent } from "../lib/util";
import { Icon } from "./Icons";

type TitleAndDescription = { title: string; body: string };
type Revision = TitleAndDescription & { revision: number };
type Draft = Revision & { editor: number };

const changedWhileEditing = (e: Error | null): Revision | null =>
  e instanceof ApiError && e.data.reason === "text_changed" ? { title: String(e.data.title), body: String(e.data.body), revision: Number(e.data.textRevision) } : null;

const sameText = (a: TitleAndDescription, b: TitleAndDescription) => a.title === b.title && a.body === b.body;

export function useDescriptionDraft(prId: number) {
  const qc = useQueryClient();
  const [draft, setDraft] = useState<Draft | null>(null);
  const editorsOpened = useRef(0);
  const sendingEditor = useRef<number | null>(null);
  const save = useMutation({
    mutationFn: async (d: Draft) => {
      try {
        await api.updatePR(prId, { title: d.title, body: d.body, expectedTextRevision: d.revision });
      } catch (e) {
        const current = changedWhileEditing(e as Error);
        if (current === null || !sameText(current, d)) throw e;
      } finally {
        if (sendingEditor.current === d.editor) sendingEditor.current = null;
      }
    },
    onSuccess: (_, submitted) => {
      setDraft((current) => (current === submitted ? null : current));
      qc.invalidateQueries({ queryKey: ["pr", prId] });
    },
  });
  const open = (pr: PR) => {
    save.reset();
    editorsOpened.current += 1;
    setDraft({ title: pr.title, body: pr.body, revision: pr.textRevision, editor: editorsOpened.current });
  };
  const submit = (d: Draft) => {
    if (sendingEditor.current === d.editor) return;
    sendingEditor.current = d.editor;
    save.mutate(d);
  };
  return { draft, setDraft, save, open, submit };
}

type Props = { pr: PR; canEdit: boolean; refreshing: boolean; description: ReturnType<typeof useDescriptionDraft>; byline?: ReactNode; actions?: ReactNode; children?: ReactNode };

export const OverviewCard = forwardRef<HTMLElement, Props>(function OverviewCard({ pr, canEdit, refreshing, description, byline, actions, children }, ref) {
  const { save, setDraft, submit } = description;
  const draft = canEdit ? description.draft : null;
  const [expanded, setExpanded] = useState(false);
  const heading = useRef<HTMLHeadingElement>(null);
  const editButton = useRef<HTMLButtonElement>(null);
  const open = () => description.open(pr);
  const cancel = () => {
    setDraft(null);
    save.reset();
  };
  const editing = draft !== null;
  const mayOpen = canEdit && !editing && !refreshing;
  const conflict = changedWhileEditing(save.error);
  const replaceCurrent = (mine: Draft, current: Revision) => {
    const over = { ...mine, revision: current.revision };
    setDraft(over);
    submit(over);
  };
  const wasEditing = useRef(editing);
  const returnFocusToEdit = useRef(false);
  useEffect(() => {
    if (wasEditing.current && !editing) returnFocusToEdit.current = true;
    wasEditing.current = editing;
    if (!returnFocusToEdit.current || !mayOpen) return;
    returnFocusToEdit.current = false;
    if (document.activeElement === document.body || !document.activeElement) editButton.current?.focus();
  }, [editing, mayOpen]);

  return (
    <section ref={ref} className="overview-card" aria-labelledby="overview-title" tabIndex={-1}>
      <div className="section-title overview-head">
        <span className="section-num overview-mark" aria-hidden>
          <Icon name="file-text" size={13} />
        </span>
        <h2 id="overview-title" ref={heading} tabIndex={-1}>
          Overview
        </h2>
        {byline}
        <span className="spacer" />
        {actions}
        {mayOpen && (
          <button ref={editButton} className="link small overview-edit" aria-label="Edit title and description" onClick={open}>
            <Icon name="pencil" size={13} />
            Edit
          </button>
        )}
      </div>
      {draft ? (
        <div className="overview-form">
          <input className="title-input" aria-label="Title" autoFocus value={draft.title} onChange={(e) => setDraft({ ...draft, title: e.target.value })} />
          <textarea rows={12} aria-label="Description (Markdown)" value={draft.body} onChange={(e) => setDraft({ ...draft, body: e.target.value })} />
          {conflict && <ChangedWhileEditing current={conflict} onReplace={() => replaceCurrent(draft, conflict)} disabled={save.isPending || !draft.title.trim()} />}
          <div className="row-end">
            {save.error && !conflict && (
              <span className="field-error spacer-right" role="alert">
                Couldn't save: {save.error.message}
              </span>
            )}
            <button onClick={cancel}>Cancel</button>
            <button className="primary" onClick={() => submit(draft)} disabled={save.isPending || !draft.title.trim()}>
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
      ) : mayOpen ? (
        <button className="link overview-prompt" onClick={open}>
          Add a description: why does this change exist?
        </button>
      ) : (
        <p className="muted overview-empty">No description.</p>
      )}
      {children}
    </section>
  );
});

function ChangedWhileEditing({ current, onReplace, disabled }: { current: TitleAndDescription; onReplace: () => void; disabled: boolean }) {
  return (
    <div className="overview-conflict" role="alert">
      <p>The title or description changed while you were editing. Your text is still in the editor. This is what it says now:</p>
      <div className="overview-current">
        <strong>{current.title}</strong>
        {current.body ? <div className="md" dangerouslySetInnerHTML={{ __html: markdown(current.body) }} /> : <p className="muted">No description.</p>}
      </div>
      <div className="row">
        <button onClick={onReplace} disabled={disabled}>
          Replace it with mine
        </button>
      </div>
    </div>
  );
}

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
