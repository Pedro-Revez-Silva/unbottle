import { useState } from "react";
import type { DiffManifest, Section } from "../lib/api";

export type DraftSection = { key: string; id?: number; title: string; body: string; hunks: string[] };

// Edits the walkthrough as sections of hunks. Dragging a file moves all its hunks in the
// current section; finer moves happen per hunk from the diff itself.
export function WalkthroughEditor({
  manifest,
  draft,
  setDraft,
  onSave,
  onCancel,
  saving,
}: {
  manifest: DiffManifest;
  draft: DraftSection[];
  setDraft: (d: DraftSection[]) => void;
  onSave: () => void;
  onCancel: () => void;
  saving: boolean;
}) {
  const [drag, setDrag] = useState<{ from: string; ids: string[] } | null>(null);
  const fileOf = new Map<string, string>();
  for (const f of manifest.files) {
    for (const h of f.hunks) fileOf.set(h.id, f.path);
    if (!f.hunks.length) fileOf.set(`file:${f.path}`, f.path);
  }
  const assigned = new Set(draft.flatMap((s) => s.hunks));
  const unassigned = [...fileOf.keys()].filter((id) => !assigned.has(id));

  const move = (ids: string[], to: string) => {
    setDraft(
      draft.map((s) => {
        const rest = s.hunks.filter((h) => !ids.includes(h));
        return s.key === to ? { ...s, hunks: [...rest, ...ids] } : { ...s, hunks: rest };
      }),
    );
  };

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
    const key = s?.key ?? "__unassigned";
    const ids = s ? s.hunks : unassigned;
    return (
      <div
        key={key}
        className={`wt-section ${s ? "" : "unassigned"}`}
        onDragOver={(e) => e.preventDefault()}
        onDrop={() => {
          if (drag && s) move(drag.ids, s.key);
          if (drag && !s) setDraft(draft.map((x) => ({ ...x, hunks: x.hunks.filter((h) => !drag.ids.includes(h)) })));
          setDrag(null);
        }}
      >
        {s ? (
          <>
            <div className="row">
              <span className="section-num">{i + 1}</span>
              <input className="title-input" value={s.title} onChange={(e) => setDraft(draft.map((x) => (x.key === s.key ? { ...x, title: e.target.value } : x)))} />
              <button className="link" onClick={() => swap(i, i - 1)} title="Move up">
                ↑
              </button>
              <button className="link" onClick={() => swap(i, i + 1)} title="Move down">
                ↓
              </button>
              <button className="link danger" onClick={() => setDraft(draft.filter((x) => x.key !== s.key))} title="Delete section (its hunks become unassigned)">
                ✕
              </button>
            </div>
            <textarea
              rows={2}
              placeholder="What should the reviewer understand here? (Markdown)"
              value={s.body}
              onChange={(e) => setDraft(draft.map((x) => (x.key === s.key ? { ...x, body: e.target.value } : x)))}
            />
          </>
        ) : (
          <div className="row">
            <strong>Unassigned</strong>
            <span className="muted small">Shown last as “Other changes”. Drag files into a section.</span>
          </div>
        )}
        <div className="wt-files">
          {groups(ids).map((g, gi) => (
            <div key={gi} className="wt-file" draggable onDragStart={() => setDrag({ from: key, ids: g.ids })} title="Drag to another section">
              <span className="grip">⋮⋮</span> {g.path}
              <span className="muted small"> · {g.ids.length} hunk{g.ids.length > 1 ? "s" : ""}</span>
            </div>
          ))}
          {ids.length === 0 && <div className="muted small drop-hint">Drop files here</div>}
        </div>
      </div>
    );
  };

  return (
    <div className="wt-editor">
      <div className="row">
        <strong>Edit walkthrough</strong>
        <span className="spacer" />
        <button onClick={() => setDraft([...draft, { key: `new:${Date.now()}`, title: `Section ${draft.length + 1}`, body: "", hunks: [] }])}>+ Section</button>
      </div>
      <p className="muted small">Order sections the way a reviewer should read them. Move individual hunks with the selector on each hunk in the diff.</p>
      {draft.map((s, i) => sectionBox(s, i))}
      {sectionBox(null, draft.length)}
      <div className="row-end">
        <button onClick={onCancel}>Cancel</button>
        <button className="primary" disabled={saving} onClick={onSave}>
          Save walkthrough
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
