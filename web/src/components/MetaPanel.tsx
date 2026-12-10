import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef, useState, type CSSProperties } from "react";
import { api, type Candidate, type Label, type PR } from "../lib/api";
import { Icon } from "./Icons";

// Reviewers, assignees, labels and draft state, edited in place and synced to GitHub.
export function MetaPanel({ pr, canEdit }: { pr: PR; canEdit: boolean }) {
  const qc = useQueryClient();
  const m = pr.meta;
  const cands = useQuery({ queryKey: ["candidates", pr.id], queryFn: () => api.candidates(pr.id), enabled: canEdit, staleTime: 5 * 60_000 });
  const update = useMutation({
    mutationFn: (body: Parameters<typeof api.updateMeta>[1]) => api.updateMeta(pr.id, body),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["pr", pr.id] }),
  });
  const org = cands.data?.org;
  const requested = [...m.reviewers, ...m.teamReviewers.map((t) => `${org ?? ""}/${t}`)];

  return (
    <div className="meta-panel">
      <Field
        label="Reviewers"
        editable={canEdit}
        values={requested}
        render={(v) => (v.includes("/") ? <span className="team"><Icon name="users" size={13} /> {v.split("/")[1]}</span> : <>@{v}</>)}
        options={(cands.data?.people ?? []).map((c: Candidate) => (c.team ? `${org}/${c.login}` : c.login))}
        onAdd={(v) => update.mutate({ addReviewers: [v] })}
        onRemove={(v) => update.mutate({ removeReviewers: [v] })}
        empty="No one requested"
      />
      <Field
        label="Assignees"
        editable={canEdit}
        values={m.assignees}
        render={(v) => <>@{v}</>}
        options={(cands.data?.people ?? []).filter((c) => !c.team).map((c) => c.login)}
        onAdd={(v) => update.mutate({ addAssignees: [v] })}
        onRemove={(v) => update.mutate({ removeAssignees: [v] })}
        empty="Unassigned"
      />
      <Field
        label="Labels"
        editable={canEdit}
        values={m.labels.map((l) => l.name)}
        render={(v) => <LabelChip l={m.labels.find((l) => l.name === v) ?? cands.data?.labels.find((l) => l.name === v) ?? { name: v, color: "888888" }} />}
        options={(cands.data?.labels ?? []).map((l) => l.name)}
        onAdd={(v) => update.mutate({ labels: [...m.labels.map((l) => l.name), v] })}
        onRemove={(v) => update.mutate({ labels: m.labels.map((l) => l.name).filter((x) => x !== v) })}
        empty="None"
      />
      {canEdit && pr.state === "open" && (
        <div className="meta-row">
          <span className="meta-label">Status</span>
          <button className="small" disabled={update.isPending} onClick={() => update.mutate({ draft: !pr.draft })}>
            {pr.draft ? "Ready for review" : "Convert to draft"}
          </button>
        </div>
      )}
      {update.error && (
        <p className="field-error" role="alert">
          Couldn't update: {update.error.message}
        </p>
      )}
    </div>
  );
}

export function LabelChip({ l }: { l: Label }) {
  return (
    <span className="label-chip" style={{ "--label": `#${l.color || "888888"}` } as CSSProperties}>
      {l.name}
    </span>
  );
}

function Field({
  label,
  values,
  options,
  render,
  onAdd,
  onRemove,
  editable,
  empty,
}: {
  label: string;
  values: string[];
  options: string[];
  render: (v: string) => React.ReactNode;
  onAdd: (v: string) => void;
  onRemove: (v: string) => void;
  editable: boolean;
  empty: string;
}) {
  const [adding, setAdding] = useState(false);
  const [q, setQ] = useState("");
  const ref = useRef<HTMLDivElement>(null);
  const addRef = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    if (!adding) return;
    const close = (e: MouseEvent) => ref.current && !ref.current.contains(e.target as Node) && setAdding(false);
    document.addEventListener("mousedown", close);
    return () => document.removeEventListener("mousedown", close);
  }, [adding]);
  const avail = options.filter((o) => !values.includes(o) && o.toLowerCase().includes(q.toLowerCase())).slice(0, 12);
  return (
    <div className="meta-row" ref={ref}>
      <span className="meta-label">{label}</span>
      <div className="meta-values">
        {values.length === 0 && <span className="muted small">{empty}</span>}
        {values.map((v) => (
          <span key={v} className="meta-value">
            {render(v)}
            {editable && (
              <button className="link x" title="Remove" aria-label={`Remove ${v} from ${label.toLowerCase()}`} onClick={() => onRemove(v)}>
                <Icon name="x" size={12} />
              </button>
            )}
          </span>
        ))}
        {editable && (
          <button ref={addRef} className="link small" aria-expanded={adding} aria-label={`Add ${label.toLowerCase()}`} onClick={() => setAdding(!adding)}>
            <Icon name="plus" size={12} />
            Add
          </button>
        )}
      </div>
      {adding && (
        <div className="picker">
          <input
            autoFocus
            value={q}
            aria-label={`Find ${label.toLowerCase()}`}
            placeholder="Filter…"
            onChange={(e) => setQ(e.target.value)}
            onKeyDown={(e) => {
              if (e.key === "Enter" && (avail[0] || q.trim())) {
                onAdd(avail[0] ?? q.trim());
                setQ("");
                setAdding(false);
              }
              if (e.key === "Escape") {
                setAdding(false);
                addRef.current?.focus();
              }
            }}
          />
          {avail.map((o) => (
            <button
              key={o}
              className="picker-item"
              onClick={() => {
                onAdd(o);
                setQ("");
                setAdding(false);
              }}
            >
              {o}
            </button>
          ))}
          {avail.length === 0 && <span className="muted small">{q.trim() ? `No matches; Enter adds “${q.trim()}”` : "No suggestions; type a name"}</span>}
        </div>
      )}
    </div>
  );
}
