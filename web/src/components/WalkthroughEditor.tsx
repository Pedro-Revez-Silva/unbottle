import { useState } from "react";
import type { DiffManifest, Section } from "../lib/api";
import { Icon } from "./Icons";
import "./WalkthroughEditor.css";

export type DraftSection = { key: string; id?: number; title: string; body: string; hunks: string[] };

// Edits the walkthrough as sections of hunks. Dragging a file (or choosing a section from its
// "Move to" menu, for keyboard and touch) moves all its hunks in the current section; finer
// moves happen per hunk from the diff itself.
export function WalkthroughEditor({
  manifest,
  draft,
  setDraft,
  onSave,
  onCancel,
  saving,
  error,
}: {
  manifest: DiffManifest;
  draft: DraftSection[];
  setDraft: (d: DraftSection[]) => void;
  onSave: () => void;
  onCancel: () => void;
  saving: boolean;
  // Why the last save failed; the draft stays open so nothing is lost.
  error?: string;
}) {
  const [drag, setDrag] = useState<{ from: string; ids: string[] } | null>(null);
  const [over, setOver] = useState<string | null>(null);
  // A section just added gets focus so its title can be typed straight away.
  const [added, setAdded] = useState<string | null>(null);
  const fileOf = new Map<string, string>();
  for (const f of manifest.files) {
    for (const h of f.hunks) fileOf.set(h.id, f.path);
    if (!f.hunks.length) fileOf.set(`file:${f.path}`, f.path);
  }
  const assigned = new Set(draft.flatMap((s) => s.hunks));
  const unassigned = [...fileOf.keys()].filter((id) => !assigned.has(id));

  // to is a section key, or null for Unassigned.
  const move = (ids: string[], to: string | null) => {
    setDraft(
      draft.map((s) => {
        const rest = s.hunks.filter((h) => !ids.includes(h));
        return s.key === to ? { ...s, hunks: [...rest, ...ids] } : { ...s, hunks: rest };
      }),
    );
  };
  const UNASSIGNED = "__unassigned";

  const groups = (ids: string[]) => {
    const out: { path: string; ids: string[] }[] = [];
    for (const id of ids) {
      const p = fileOf.get(id) ?? "?";
      const last = out[out.length - 1];
      if (last && last.path === p) last.ids.push(id);
      else out.push({ path: p, ids: [id] });
    }
    return out;
  };

  const swap = (i: number, j: number) => {
    if (j < 0 || j >= draft.length) return;
    const d = [...draft];
    [d[i], d[j]] = [d[j], d[i]];
    setDraft(d);
  };

  const sectionBox = (s: DraftSection | null, i: number) => {
    const key = s?.key ?? UNASSIGNED;
    const ids = s ? s.hunks : unassigned;
    const name = s ? `section ${i + 1}` : "Unassigned";
    return (
      <div
        key={key}
        className={`wt-section ${s ? "" : "unassigned"} ${drag && over === key ? "drag-over" : ""}`}
        role="group"
        aria-label={s ? `Section ${i + 1}: ${s.title || "untitled"}` : "Unassigned changes"}
        onDragOver={(e) => {
          e.preventDefault();
          if (over !== key) setOver(key);
        }}
        onDragLeave={(e) => {
          if (!e.currentTarget.contains(e.relatedTarget as Node | null)) setOver((o) => (o === key ? null : o));
        }}
        onDrop={(e) => {
          e.preventDefault();
          if (drag) move(drag.ids, s ? s.key : null);
          setDrag(null);
          setOver(null);
        }}
      >
        {s ? (
          <>
            <div className="row">
              <span className="section-num">{i + 1}</span>
              <input
                className="title-input"
                aria-label={`Section ${i + 1} title`}
                autoFocus={s.key === added}
                value={s.title}
                onChange={(e) => setDraft(draft.map((x) => (x.key === s.key ? { ...x, title: e.target.value } : x)))}
              />
              <button className="link" onClick={() => swap(i, i - 1)} disabled={i === 0} title="Move up" aria-label={`Move section ${i + 1} up`}>
                <Icon name="arrow-up" size={14} />
              </button>
              <button className="link" onClick={() => swap(i, i + 1)} disabled={i === draft.length - 1} title="Move down" aria-label={`Move section ${i + 1} down`}>
                <Icon name="arrow-down" size={14} />
              </button>
              <button
                className="link danger"
                onClick={() => setDraft(draft.filter((x) => x.key !== s.key))}
                title="Delete section (its hunks become unassigned)"
                aria-label={`Delete section ${i + 1} (its hunks become unassigned)`}
              >
                <Icon name="x" size={14} />
              </button>
            </div>
            <textarea
              rows={2}
              aria-label={`Section ${i + 1} description`}
              placeholder="What should the reviewer understand here? (Markdown)"
              value={s.body}
              onChange={(e) => setDraft(draft.map((x) => (x.key === s.key ? { ...x, body: e.target.value } : x)))}
            />
          </>
        ) : (
          <div className="row">
            <strong>Unassigned</strong>
            <span className="muted small">Shown last as “Other changes”. Drag files into a section, or use “Move to”.</span>
          </div>
        )}
        <div className="wt-files">
          {groups(ids).map((g, gi) => (
            <div
              key={gi}
              className={`wt-file ${drag?.ids === g.ids ? "dragging" : ""}`}
              draggable
              onDragStart={(e) => {
                // Firefox only starts a drag that carries data.
                e.dataTransfer.setData("text/plain", g.path);
                e.dataTransfer.effectAllowed = "move";
                setDrag({ from: key, ids: g.ids });
              }}
              onDragEnd={() => {
                setDrag(null);
                setOver(null);
              }}
              title="Drag to another section"
            >
              <span className="grip" aria-hidden>
                <Icon name="grip-vertical" size={13} />
              </span>
              <span className="wt-file-path">
                {g.path}
                <span className="muted small"> · {g.ids.length} hunk{g.ids.length > 1 ? "s" : ""}</span>
              </span>
              <select
                className="wt-move"
                aria-label={`Move ${g.path} (${name}) to`}
                value=""
                onChange={(e) => {
                  if (e.target.value) move(g.ids, e.target.value === UNASSIGNED ? null : e.target.value);
                }}
              >
                <option value="">Move to…</option>
                {draft.map((x, xi) =>
                  x.key === key ? null : (
                    <option key={x.key} value={x.key}>
                      {xi + 1}. {x.title || "Untitled"}
                    </option>
                  ),
                )}
                {s && <option value={UNASSIGNED}>Unassigned</option>}
              </select>
            </div>
          ))}
          {ids.length === 0 && <div className="muted small drop-hint">{s ? "Drop files here" : "Every change is in a section."}</div>}
        </div>
      </div>
    );
  };

  return (
    <div className="wt-editor">
      <div className="row">
        <strong>Edit walkthrough</strong>
        <span className="spacer" />
        <button
          onClick={() => {
            const key = `new:${Date.now()}`;
            setAdded(key);
            setDraft([...draft, { key, title: `Section ${draft.length + 1}`, body: "", hunks: [] }]);
          }}
        >
          + Section
        </button>
      </div>
      <p className="muted small">Order sections the way a reviewer should read them. Move individual hunks with the selector on each hunk in the diff.</p>
      {draft.map((s, i) => sectionBox(s, i))}
      {sectionBox(null, draft.length)}
      {error && !saving && (
        <p className="warn small wt-error" role="alert">
          Couldn't save the walkthrough: {error}
        </p>
      )}
      <div className="row-end">
        <button onClick={onCancel} disabled={saving}>
          Cancel
        </button>
        <button className="primary" disabled={saving} onClick={onSave}>
          {saving ? "Saving…" : "Save walkthrough"}
        </button>
      </div>
    </div>
  );
}

export function draftFrom(sections: Section[]): DraftSection[] {
  // Starting from the automatic order gives authors a sensible first draft to reshape.
  return sections
    .filter((s) => s.key !== "auto:unassigned")
    .map((s) => ({ key: s.key, id: s.id, title: s.title, body: s.auto ? "" : s.body, hunks: s.hunks.map((h) => h.hunkId) }));
}
