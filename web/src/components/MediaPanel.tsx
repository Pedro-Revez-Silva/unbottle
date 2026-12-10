import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useId, useLayoutEffect, useMemo, useRef, useState } from "react";
import { api, uploadMedia, type Chapter, type DiagramStep, type Media, type MediaList, type Section, type SectionPlacement } from "../lib/api";
import { authoredSections, sectionStatus, withPlacement, withSectionPlacement } from "../lib/evidence";
import { bytes, clock, sectionLabel } from "../lib/util";
import { CompareSlider } from "./CompareSlider";
import { DiagramPlayer } from "./DiagramPlayer";
import type { Focus } from "./DiffView";
import { Icon, MEDIA_ICON } from "./Icons";
import { VideoPlayer } from "./VideoPlayer";
import "./media.css";

type Props = {
  prId: number;
  media: Media[];
  sections: Section[];
  onFocus: (f: Focus) => void;
  storage: boolean;
  currentCode: () => CodeOnScreen | undefined;
  codeOnScreen: boolean;
  onLinkingCode?: (active: boolean) => void;
  canPlace: boolean;
};

type Upload = { id: number; name: string; file: Blob; progress: number; error?: string };

type SectionChange = { media: Media; sectionId: number } | { media: Media; remove: SectionPlacement };

export function MediaPanel({ prId, media, sections, onFocus, storage, currentCode, codeOnScreen, onLinkingCode, canPlace }: Props) {
  const qc = useQueryClient();
  // The media shown; null (or an item not listed yet) falls back to the first one.
  const [selected, setSelected] = useState<number | null>(null);
  const [follow, setFollow] = useState(true);
  const [mode, setMode] = useState<"view" | "chapters" | "diagram" | "new-diagram" | "new-compare">("view");
  const linkingCode = mode === "chapters" || mode === "diagram" || mode === "new-diagram";
  useEffect(() => {
    onLinkingCode?.(linkingCode);
    return () => onLinkingCode?.(false);
  }, [linkingCode, onLinkingCode]);
  const [openGroups, setOpenGroups] = useState<Set<string>>(new Set());
  const [seekTo, setSeekTo] = useState<{ sec: number; nonce: number } | null>(null);
  const [uploads, setUploads] = useState<Upload[]>([]);
  const [dropping, setDropping] = useState(false);
  const [dropRefused, setDropRefused] = useState(false);
  const [recordProblem, setRecordProblem] = useState("");
  const nextUpload = useRef(0);
  // Read when an upload finishes: it shouldn't pull the author out of an open editor.
  const modeNow = useRef(mode);
  modeNow.current = mode;
  const fileInput = useRef<HTMLInputElement>(null);
  // Resolves once the list has been refetched, so a newly created item can be selected.
  const invalidate = () => qc.invalidateQueries({ queryKey: ["media", prId] });

  const current = media.find((m) => m.id === selected) ?? media[0];

  // Each upload keeps its own id: several files can be in flight, and a failed one keeps its
  // file so it can be retried.
  const send = async (id: number, file: Blob, name: string) => {
    const patch = (u: Partial<Upload>) => setUploads((us) => us.map((x) => (x.id === id ? { ...x, ...u } : x)));
    try {
      const res = await uploadMedia(prId, file, name, "", (f) => patch({ progress: f }));
      await invalidate();
      setUploads((us) => us.filter((x) => x.id !== id));
      if (res[0] && modeNow.current === "view") setSelected(res[0].id);
    } catch (e) {
      patch({ error: String((e as Error).message) });
    }
  };
  const upload = (file: Blob, name: string) => {
    const id = ++nextUpload.current;
    setUploads((us) => [...us, { id, name, file, progress: 0 }]);
    send(id, file, name);
  };
  const retry = (u: Upload) => {
    setUploads((us) => us.map((x) => (x.id === u.id ? { ...x, progress: 0, error: undefined } : x)));
    send(u.id, u.file, u.name);
  };

  const del = useMutation({
    mutationFn: (id: number) => api.deleteMedia(id),
    onSuccess: () => {
      setSelected(null);
      setMode("view");
      return invalidate();
    },
  });
  const rebase = useMutation({ mutationFn: (id: number) => api.updateMedia(id, { rebase: true }), onSuccess: () => invalidate() });
  const placement = useMutation({
    mutationFn: async (m: Media): Promise<Pick<Media, "id" | "placement">> => {
      if (!m.placement) return { id: m.id, placement: await api.placeMedia(m.id, "overview") };
      await api.unplaceMedia(m.id);
      return { id: m.id, placement: undefined };
    },
    onSuccess: ({ id, placement }) => {
      qc.setQueryData<MediaList>(["media", prId], (list) => withPlacement(list, id, placement));
      return invalidate();
    },
  });
  const inSection = useMutation({
    mutationFn: async (change: SectionChange): Promise<Pick<Media, "id" | "sectionPlacement">> => {
      const id = change.media.id;
      if ("remove" in change) {
        await api.unplaceFromSection(id, change.remove);
        return { id, sectionPlacement: undefined };
      }
      const { sectionId, position } = await api.placeInSection(id, change.sectionId);
      return { id, sectionPlacement: { sectionId, position } };
    },
    onSuccess: ({ id, sectionPlacement }) => {
      qc.setQueryData<MediaList>(["media", prId], (list) => withSectionPlacement(list, id, sectionPlacement));
      return invalidate();
    },
    onError: () => invalidate(),
  });

  const select = (m: Media) => {
    setSelected(m.id);
    setSeekTo(null);
    setMode("view");
    del.reset();
    rebase.reset();
    placement.reset();
    inSection.reset();
  };
  const toggleGroup = (g: string) =>
    setOpenGroups((s) => {
      const n = new Set(s);
      if (n.has(g)) n.delete(g);
      else n.add(g);
      return n;
    });
  const authored = useMemo(() => authoredSections(sections), [sections]);
  const tab = (m: Media) => {
    const status = sectionStatus(m, authored);
    const steps = m.diagram?.steps.length ?? 0;
    return (
      <button key={m.id} className={`media-tab ${current?.id === m.id ? "active" : ""}`} aria-pressed={current?.id === m.id} onClick={() => select(m)}>
        <Icon name={MEDIA_ICON[m.kind]} size={14} />
        <span className="media-tab-title" title={m.title}>
          {m.title}
        </span>
        <span className="media-tab-meta" aria-hidden>
          {m.placement && (
            <span title="Shown in the Overview">
              <Icon name="file-text" size={12} />
            </span>
          )}
          {status.kind === "placed" && status.in && <span title={`In section ${status.in.ordinal}`}>§{status.in.ordinal}</span>}
          {m.duration > 0 && <span>{clock(m.duration)}</span>}
          {steps > 0 && <span>{`${steps} ${steps === 1 ? "step" : "steps"}`}</span>}
        </span>
        {m.stale && <span className="warn-dot" title="Code changed since this was attached" />}
      </button>
    );
  };
  const images = media.filter((m) => m.kind === "image" && m.status === "ready");
  const facts = current && [current.size > 0 && bytes(current.size), current.duration > 0 && clock(current.duration), current.group, current.headSha?.slice(0, 7)].filter(Boolean).join(" · ");
  const toOverview = current && (current.kind === "compare" || (current.kind === "diagram" && mode !== "diagram") || (current.kind === "video" && current.status === "ready" && mode !== "chapters"));
  const toSection = current && (current.kind === "compare" || (current.kind === "diagram" && mode !== "diagram"));
  const actionError = (del.error ?? rebase.error ?? placement.error ?? inSection.error)?.message;

  return (
    <div
      className={`media-panel ${dropping ? "dropping" : ""}`}
      onDragOver={(e) => {
        e.preventDefault();
        if (e.dataTransfer.types.includes("Files")) setDropping(true);
      }}
      onDragLeave={(e) => {
        if (!e.currentTarget.contains(e.relatedTarget as Node | null)) setDropping(false);
      }}
      onDrop={(e) => {
        e.preventDefault();
        setDropping(false);
        const files = Array.from(e.dataTransfer.files);
        if (!files.length) return;
        setDropRefused(!storage);
        if (!storage) return;
        for (const f of files) upload(f, f.name);
      }}
    >
      <div className="media-tabs">
        <div className="media-add">
          <button className="small" disabled={!storage} title={storage ? "Upload videos or images" : "Configure S3 storage to enable uploads"} onClick={() => fileInput.current?.click()}>
            <Icon name="upload" size={13} />
            Upload
          </button>
          <Recorder
            disabled={!storage}
            onProblem={setRecordProblem}
            onDone={(blob) => upload(blob, `recording-${new Date().toISOString().replace(/[:.]/g, "-")}.webm`)}
          />
          {canPlace && (
            <button className="small" onClick={() => setMode("new-diagram")}>
              <Icon name="workflow" size={13} />
              New diagram
            </button>
          )}
          {images.length >= 2 && (
            <button className="small" onClick={() => setMode("new-compare")}>
              <Icon name="columns-2" size={13} />
              Compare
            </button>
          )}
          <input
            ref={fileInput}
            type="file"
            hidden
            multiple
            accept="video/*,image/*,.html,.svg"
            onChange={(e) => {
              for (const f of Array.from(e.target.files ?? [])) upload(f, f.name);
              e.target.value = "";
            }}
          />
        </div>
        {media.length > 0 && (
          <div className="media-list">
            {groupMedia(media).map((g) =>
              "id" in g ? (
                tab(g)
              ) : (
                <div key={`g:${g.name}`} className={`media-group ${openGroups.has(g.name) ? "open" : ""}`}>
                  <button
                    className={`media-tab group ${!openGroups.has(g.name) && g.items.some((m) => m.id === current?.id) ? "active" : ""}`}
                    aria-expanded={openGroups.has(g.name)}
                    onClick={() => toggleGroup(g.name)}
                    title={g.name}
                  >
                    <Icon name="chevron-right" size={14} />
                    <span className="media-tab-title">{g.name}</span>
                    <span className="count">{g.items.length}</span>
                    {g.items.some((m) => m.stale) && <span className="warn-dot" title="Code changed since some of these were attached" />}
                  </button>
                  {openGroups.has(g.name) && <div className="media-group-items">{g.items.map(tab)}</div>}
                </div>
              ),
            )}
          </div>
        )}
      </div>

      {dropRefused && !storage && (
        <p className="warn small drop-note" role="alert">
          Uploads are disabled because object storage isn't configured.
        </p>
      )}

      {recordProblem && (
        <p className="warn small drop-note" role="alert">
          {recordProblem}
        </p>
      )}

      {uploads.map((u) => (
        <div key={u.id} className={`upload ${u.error ? "failed" : ""}`}>
          <span className="upload-name" title={u.name}>
            {u.name}
          </span>
          {u.error ? (
            <>
              <button className="link small" onClick={() => retry(u)}>
                Retry
              </button>
              <button className="link small" onClick={() => setUploads((us) => us.filter((x) => x.id !== u.id))}>
                Dismiss
              </button>
              <span className="warn small upload-error" role="alert">
                Upload failed: {u.error}
              </span>
            </>
          ) : (
            <span className="muted small">{Math.round(u.progress * 100)}%</span>
          )}
          {!u.error && (
            <div
              className="bar"
              style={{ width: `${u.progress * 100}%` }}
              role="progressbar"
              aria-label={`Uploading ${u.name}`}
              aria-valuemin={0}
              aria-valuemax={100}
              aria-valuenow={Math.round(u.progress * 100)}
            />
          )}
        </div>
      ))}

      {media.some((m) => m.transcript === "ready") && (
        <TranscriptSearch
          prId={prId}
          onPick={(mid, sec) => {
            setSelected(mid);
            setMode("view");
            setSeekTo({ sec, nonce: Date.now() });
          }}
        />
      )}

      {mode === "new-compare" && (
        <CompareEditor
          images={images}
          onCancel={() => setMode("view")}
          onSave={async (before, after, title) => {
            const m = await api.createCompare(prId, { before, after, title });
            await invalidate();
            setSelected(m.id);
            setMode("view");
          }}
        />
      )}

      {mode === "new-diagram" && (
        <DiagramEditor
          sections={sections}
          currentCode={currentCode}
          codeOnScreen={codeOnScreen}
          onCancel={() => setMode("view")}
          onSave={async (title, steps) => {
            const m = await api.createDiagram(prId, title, steps);
            await invalidate();
            setSelected(m.id);
            setMode("view");
          }}
        />
      )}

      {mode !== "new-diagram" && mode !== "new-compare" && !current && (
        <div className="empty media-empty">
          <Icon name="film" size={40} strokeWidth={1.25} />
          <p>
            <strong>Show, don't tell.</strong> {storage ? "Record your screen, drop a video or image here, or build a step-by-step diagram." : "Build a step-by-step diagram of the change."}
          </p>
          {storage && <p className="muted small">Add chapters to a video to link each part to the code it talks about.</p>}
          {!storage && <p className="warn small">Object storage isn't configured, so uploads are disabled. Diagrams still work.</p>}
        </div>
      )}

      {mode !== "new-diagram" && mode !== "new-compare" && current && (
        <div className="media-body">
          {current.stale && (
            <div className="stale">
              <Icon name="triangle-alert" size={14} />
              <span>
                Code changed since this was attached: {current.staleFiles?.slice(0, 3).join(", ")}
                {(current.staleFiles?.length ?? 0) > 3 && ` +${current.staleFiles!.length - 3} more`}
              </span>
              {canPlace && (
                <button className="small" disabled={rebase.isPending} onClick={() => rebase.mutate(current.id)}>
                  Still accurate
                </button>
              )}
            </div>
          )}
          {current.status === "processing" && (
            <div className="processing" role="status">
              Processing video… it will appear here when ready.
            </div>
          )}
          {current.status === "failed" && (
            <div className="warn" role="alert">
              Processing failed{current.error ? `: ${current.error}` : "."}
            </div>
          )}

          {current.kind === "video" && current.status === "ready" && mode !== "chapters" && (
            <VideoPlayer key={current.id} media={current} follow={follow} onFocus={onFocus} seekTo={seekTo} />
          )}
          {current.kind === "video" && current.status === "ready" && mode === "chapters" && (
            <ChapterEditor
              key={current.id}
              media={current}
              sections={sections}
              currentCode={currentCode}
              codeOnScreen={codeOnScreen}
              onCancel={() => setMode("view")}
              onSaved={async () => {
                await invalidate();
                setMode("view");
              }}
            />
          )}
          {current.kind === "image" && current.url && <img className="media-img" src={current.url} alt={current.title} />}
          {current.kind === "compare" && current.url && current.beforeUrl && <CompareSlider key={current.id} media={current} />}
          {current.kind === "html" && current.url && (
            // Served with a CSP sandbox header too; the iframe sandbox gives it an opaque origin.
            <iframe className="media-html" src={current.url} sandbox="allow-scripts" title={current.title} />
          )}
          {current.kind === "diagram" && current.diagram && mode !== "diagram" && (
            <DiagramPlayer key={current.id} steps={current.diagram.steps} onFocus={onFocus} follow={follow} />
          )}
          {current.kind === "diagram" && current.diagram && mode === "diagram" && (
            <DiagramEditor
              key={current.id}
              initial={{ title: current.title, steps: current.diagram.steps }}
              sections={sections}
              currentCode={currentCode}
              codeOnScreen={codeOnScreen}
              onCancel={() => setMode("view")}
              onSave={async (title, steps) => {
                await api.updateMedia(current.id, { title, steps });
                await invalidate();
                setMode("view");
              }}
            />
          )}

          {actionError && (
            <p className="warn small form-error" role="alert">
              {del.error ? "Couldn't remove this: " : "Couldn't update this: "}
              {actionError}
            </p>
          )}
          <div className="media-meta">
            <div className="media-facts">
              <strong>{current.title}</strong>
              <span className="muted small">{facts}</span>
            </div>
            <label className="check">
              <input type="checkbox" checked={follow} onChange={(e) => setFollow(e.target.checked)} /> Follow along in code
            </label>
            {canPlace && (
              <div className="media-actions">
                {current.kind === "video" && current.status === "ready" && mode !== "chapters" && (
                  <button className="small" onClick={() => setMode("chapters")}>
                    <Icon name="pencil" size={13} />
                    Edit chapters
                  </button>
                )}
                {current.kind === "diagram" && mode !== "diagram" && (
                  <button className="small" onClick={() => setMode("diagram")}>
                    <Icon name="pencil" size={13} />
                    Edit
                  </button>
                )}
                {(toOverview || toSection) && (
                  <div className="media-placement" role="group" aria-label="Placement">
                    <span className="eyebrow" aria-hidden>
                      Placement
                    </span>
                    {toOverview && (
                      <button className="link small" aria-disabled={placement.isPending} onClick={() => placement.isPending || placement.mutate(current)}>
                        {current.placement ? "Remove from Overview" : "Show in Overview"}
                      </button>
                    )}
                    {toSection && (
                      <SectionPlacementActions
                        media={current}
                        sections={sections}
                        pending={inSection.isPending}
                        onPlace={(sectionId) => inSection.isPending || inSection.mutate({ media: current, sectionId })}
                        onRemove={(seen) => inSection.isPending || inSection.mutate({ media: current, remove: seen })}
                      />
                    )}
                  </div>
                )}
                <button
                  className="link small media-remove"
                  disabled={del.isPending}
                  onClick={() => confirm(`Remove "${current.title}"?`) && del.mutate(current.id)}
                >
                  <Icon name="trash-2" size={13} />
                  {del.isPending ? "Removing…" : "Remove"}
                </button>
              </div>
            )}
          </div>
        </div>
      )}
    </div>
  );
}

type SectionPlacementProps = {
  media: Media;
  sections: Section[];
  pending: boolean;
  onPlace: (sectionId: number) => void;
  onRemove: (seen: SectionPlacement) => void;
};

function SectionPlacementActions(props: SectionPlacementProps) {
  const box = useRef<HTMLSpanElement>(null);
  const kind = sectionStatus(props.media, []).kind;
  const [shownKind, setShownKind] = useState(kind);
  useLayoutEffect(() => {
    if (kind === shownKind) return;
    setShownKind(kind);
    const focused = document.activeElement;
    if (!focused || focused === document.body) box.current?.querySelector("button")?.focus();
  }, [kind, shownKind]);
  return (
    <span ref={box} className="placement-actions">
      <SectionPlacementControls {...props} />
    </span>
  );
}

function SectionPlacementControls({ media, sections, pending, onPlace, onRemove }: SectionPlacementProps) {
  const [chosen, setChosen] = useState<number | null>(null);
  const authored = useMemo(() => authoredSections(sections), [sections]);
  const status = sectionStatus(media, authored);
  if (status.kind === "placed")
    return (
      <>
        <button className="link" aria-disabled={pending} onClick={() => onRemove(status.placed)}>
          Remove from section
        </button>
        <span className="muted small">{status.in ? `In section ${status.in.ordinal}, “${status.in.section.title}”` : "In a walkthrough section"}</span>
      </>
    );
  const target = authored.find((a) => a.section.id === chosen) ?? authored[0];
  return (
    <>
      {status.kind === "removed" && (
        <span className="warn small placement-note">
          {target ? "Its walkthrough section was removed. Place it again, or " : "Its walkthrough section was removed: "}
          <button className="link small" aria-disabled={pending} onClick={() => onRemove(status.placed)}>
            clear its placement
          </button>
          .
        </span>
      )}
      {target && (
        <span className="place-in-section">
          <select aria-label="Walkthrough section" value={target.section.id} onChange={(e) => setChosen(Number(e.target.value))}>
            {authored.map((a) => (
              <option key={a.section.key} value={a.section.id}>
                {`${a.ordinal}. ${sectionLabel(a.section.title, a.ordinal)}`}
              </option>
            ))}
          </select>
          <button className="link" aria-disabled={pending} onClick={() => onPlace(target.section.id)}>
            Place in section
          </button>
        </span>
      )}
    </>
  );
}

type Group = { name: string; items: Media[] };

// Ungrouped media stays in upload order; each group appears once, where its first item was.
function groupMedia(media: Media[]): (Media | Group)[] {
  const out: (Media | Group)[] = [];
  const groups = new Map<string, Group>();
  for (const m of media) {
    if (!m.group) {
      out.push(m);
      continue;
    }
    let g = groups.get(m.group);
    if (!g) {
      g = { name: m.group, items: [] };
      groups.set(m.group, g);
      out.push(g);
    }
    g.items.push(m);
  }
  return out;
}

// One save at a time, with the failure kept on screen next to the button that caused it.
function useSave() {
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState("");
  const run = async (fn: () => Promise<void>) => {
    if (saving) return;
    setSaving(true);
    setError("");
    try {
      await fn();
    } catch (e) {
      setError(String((e as Error).message));
    } finally {
      setSaving(false);
    }
  };
  return { saving, error, run };
}

function SaveError({ error, what }: { error: string; what: string }) {
  if (!error) return null;
  return (
    <p className="warn small form-error" role="alert">
      Couldn't save the {what}: {error}
    </p>
  );
}

function TranscriptSearch({ prId, onPick }: { prId: number; onPick: (mediaId: number, sec: number) => void }) {
  const [text, setText] = useState("");
  const [q, setQ] = useState("");
  useEffect(() => {
    const t = setTimeout(() => setQ(text.trim()), 250);
    return () => clearTimeout(t);
  }, [text]);
  const hits = useQuery({ queryKey: ["media-search", prId, q], queryFn: () => api.searchMedia(prId, q), enabled: q !== "" });
  return (
    <div className="transcript-search">
      <input
        type="search"
        aria-label="Search video transcripts"
        placeholder="Search what was said in videos…"
        value={text}
        onChange={(e) => setText(e.target.value)}
      />
      {q !== "" && hits.isError && (
        <p className="warn small form-error" role="alert">
          Search failed: {hits.error.message}{" "}
          <button className="link small" onClick={() => hits.refetch()}>
            Try again
          </button>
        </p>
      )}
      {q !== "" && hits.data && (
        <ul className="search-hits" aria-label="Transcript matches">
          {hits.data.length === 0 && <li className="muted small">No matches</li>}
          {hits.data.map((h, i) => (
            <li key={i}>
              <button className="list-button" onClick={() => onPick(h.mediaId, h.start)}>
                <span className="muted">
                  {h.title} · {clock(h.start)}
                </span>{" "}
                {h.text}
              </button>
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

function CompareEditor({
  images,
  onSave,
  onCancel,
}: {
  images: Media[];
  onSave: (before: number, after: number, title: string) => Promise<void>;
  onCancel: () => void;
}) {
  const [before, setBefore] = useState(images[0]?.id ?? 0);
  const [after, setAfter] = useState(images[1]?.id ?? images[0]?.id ?? 0);
  const [title, setTitle] = useState("");
  const save = useSave();
  if (images.length < 2) {
    return (
      <div className="compare-editor">
        <p className="muted small">Need at least two ready images to create a comparison.</p>
        <div className="row-end">
          <button onClick={onCancel}>Close</button>
        </div>
      </div>
    );
  }
  const pick = (value: number, set: (n: number) => void, label: string) => (
    <label className="row">
      <span className="muted small">{label}</span>
      <select value={value} onChange={(e) => set(Number(e.target.value))}>
        {images.map((m) => (
          <option key={m.id} value={m.id}>
            {m.group ? `${m.group} / ` : ""}
            {m.title}
          </option>
        ))}
      </select>
    </label>
  );
  return (
    <div className="compare-editor">
      <input className="title-input" aria-label="Comparison title" placeholder="Title (optional)" value={title} onChange={(e) => setTitle(e.target.value)} />
      {pick(before, setBefore, "Before")}
      {pick(after, setAfter, "After")}
      {before === after && <p className="muted small form-error">Pick two different images.</p>}
      <SaveError error={save.error} what="comparison" />
      <div className="row-end">
        <button onClick={onCancel}>Cancel</button>
        <button className="primary" disabled={before === after || save.saving} onClick={() => save.run(() => onSave(before, after, title))}>
          {save.saving ? "Creating…" : "Create comparison"}
        </button>
      </div>
    </div>
  );
}

// Records screen (+ optional mic) in the browser and uploads the result as a walkthrough video.
const canRecord = () => typeof MediaRecorder !== "undefined" && typeof navigator.mediaDevices?.getDisplayMedia === "function";

function Recorder({ onDone, onProblem, disabled }: { onDone: (b: Blob) => void; onProblem: (message: string) => void; disabled: boolean }) {
  const [rec, setRec] = useState<MediaRecorder | null>(null);
  const [starting, setStarting] = useState(false);
  const [secs, setSecs] = useState(0);
  // The capture in progress, and whether the panel is still open: a ref, so a second click
  // in the same tick or a picker that resolves after the panel closed sees the current state.
  const capture = useRef<{ recorder?: MediaRecorder; tracks: MediaStreamTrack[] } | null>(null);
  const mounted = useRef(true);
  const supported = canRecord();
  useEffect(() => {
    if (!rec) return;
    const t = setInterval(() => setSecs((s) => s + 1), 1000);
    return () => clearInterval(t);
  }, [rec]);

  // Leaving the panel mid-recording (another tab, another PR) discards the recording: nothing
  // keeps sharing the screen or microphone, and nothing the author didn't finish is uploaded.
  useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
      const c = capture.current;
      capture.current = null;
      if (!c) return;
      if (c.recorder) {
        c.recorder.ondataavailable = null;
        c.recorder.onstop = null;
        if (c.recorder.state !== "inactive") c.recorder.stop();
      }
      c.tracks.forEach((t) => t.stop());
    };
  }, []);

  const start = async () => {
    if (capture.current || !supported) return;
    const c: { recorder?: MediaRecorder; tracks: MediaStreamTrack[] } = { tracks: [] };
    capture.current = c;
    const release = () => {
      c.tracks.forEach((t) => t.stop());
      if (capture.current === c) capture.current = null;
    };
    onProblem("");
    setStarting(true);
    try {
      const screen = await navigator.mediaDevices.getDisplayMedia({ video: { frameRate: 30 }, audio: true });
      c.tracks.push(...screen.getTracks());
      if (capture.current !== c) return release();
      try {
        const mic = await navigator.mediaDevices.getUserMedia({ audio: true });
        c.tracks.push(...mic.getAudioTracks());
      } catch {
        // Recording without narration is still useful.
      }
      // The panel closed, or the share ended, while the microphone was being asked for.
      if (capture.current !== c || screen.getVideoTracks().every((t) => t.readyState === "ended")) return release();
      const mime = ["video/webm;codecs=vp9,opus", "video/webm;codecs=vp8,opus", "video/webm"].find((m) => MediaRecorder.isTypeSupported(m));
      const r = new MediaRecorder(new MediaStream(c.tracks), mime ? { mimeType: mime } : undefined);
      const chunks: Blob[] = [];
      r.ondataavailable = (e) => {
        if (e.data.size) chunks.push(e.data);
      };
      r.onstop = () => {
        release();
        setRec(null);
        const blob = new Blob(chunks, { type: "video/webm" });
        if (blob.size) onDone(blob);
        else onProblem("The recording was empty, so nothing was uploaded.");
      };
      // Ending the share from the browser's own controls finishes the recording.
      screen.getVideoTracks()[0]?.addEventListener("ended", () => r.state === "recording" && r.stop());
      r.start(1000);
      c.recorder = r;
      setSecs(0);
      setRec(r);
    } catch (e) {
      release();
      if (!mounted.current) return;
      const err = e as DOMException;
      // Closing the picker is a choice, not an error (Chrome reports it as "Permission denied").
      if (err.name === "AbortError" || (err.name === "NotAllowedError" && !/system/i.test(err.message))) return;
      onProblem(
        err.name === "NotAllowedError"
          ? "Screen recording is blocked by your system's privacy settings. Allow the browser to record the screen, then try again."
          : `Couldn't start recording: ${err.message || err.name}`,
      );
    } finally {
      if (mounted.current) setStarting(false);
    }
  };

  if (rec)
    return (
      <button className="small recording" aria-label={`Stop recording (${clock(secs)}) and upload it`} onClick={() => rec.state !== "inactive" && rec.stop()}>
        <Icon name="square" size={11} fill="currentColor" />
        Stop {clock(secs)}
      </button>
    );
  if (starting)
    return (
      <button className="small" disabled aria-busy="true">
        Choose what to share…
      </button>
    );
  return (
    <button
      className="small"
      disabled={disabled || !supported}
      title={!supported ? "This browser can't record the screen. Upload a recording instead." : disabled ? "Configure S3 storage to enable recording" : "Record your screen, with your microphone if you allow it"}
      onClick={start}
    >
      <Icon name="video" size={13} />
      Record
    </button>
  );
}

type CodeOnScreen = { filePath?: string; line?: number; sectionKey?: string };

const wholeLink = ({ sectionKey, filePath, line }: CodeOnScreen): CodeOnScreen => ({ sectionKey, filePath, line });

function useCodeLink(currentCode: Props["currentCode"], codeOnScreen: boolean) {
  const hintId = useId();
  const [missed, setMissed] = useState(false);
  useEffect(() => {
    if (!codeOnScreen) setMissed(false);
  }, [codeOnScreen]);
  const showHint = !codeOnScreen || missed;
  return {
    link: (apply: (code: CodeOnScreen) => void) => {
      const code = currentCode();
      setMissed(!code);
      if (code) apply(code);
    },
    hintId: showHint ? hintId : undefined,
    hint: showHint && (
      <p id={hintId} className="muted small code-link-hint">
        No code on screen: scroll the diff to the code you want to link.
      </p>
    ),
  };
}

function ChapterEditor({
  media,
  sections,
  currentCode,
  codeOnScreen,
  onCancel,
  onSaved,
}: {
  media: Media;
  sections: Section[];
  currentCode: Props["currentCode"];
  codeOnScreen: boolean;
  onCancel: () => void;
  onSaved: () => Promise<void>;
}) {
  const video = useRef<HTMLVideoElement>(null);
  const [chapters, setChapters] = useState<Chapter[]>(media.chapters);
  const save = useSave();
  const update = (i: number, c: Partial<Chapter>) => setChapters((cs) => cs.map((x, j) => (j === i ? { ...x, ...c } : x)));
  const codeLink = useCodeLink(currentCode, codeOnScreen);

  const add = () => {
    const t = video.current?.currentTime ?? 0;
    const code = currentCode() ?? {};
    const sec = sections.find((s) => s.key === code.sectionKey);
    setChapters((cs) =>
      [...cs, { startSec: Math.round(t * 10) / 10, title: sec?.title ?? `Chapter ${cs.length + 1}`, ...code }].sort((a, b) => a.startSec - b.startSec),
    );
  };

  return (
    <div className="chapter-editor">
      <video ref={video} src={media.url} poster={media.posterUrl} controls preload="metadata" />
      <p className="muted small">Pause where a topic starts and scroll the diff to the code being discussed, then click “Add chapter here”.</p>
      <button aria-label="+ Add chapter here" onClick={add}>
        <Icon name="plus" size={14} />
        Add chapter here
      </button>
      {codeLink.hint}
      {chapters.length === 0 && <p className="muted small form-error">No chapters yet.</p>}
      {chapters.map((c, i) => (
        <div key={i} className="chapter-edit">
          <input
            className="time"
            type="number"
            step="0.1"
            min="0"
            aria-label={`Chapter ${i + 1} start (seconds)`}
            value={c.startSec}
            onChange={(e) => update(i, { startSec: Number(e.target.value) })}
          />
          <input aria-label={`Chapter ${i + 1} title`} value={c.title} onChange={(e) => update(i, { title: e.target.value })} />
          <select aria-label={`Chapter ${i + 1} section`} value={c.sectionKey ?? ""} onChange={(e) => update(i, wholeLink({ sectionKey: e.target.value || undefined }))}>
            <option value="">No section</option>
            {sections.map((s) => (
              <option key={s.key} value={s.key}>
                {s.title}
              </option>
            ))}
          </select>
          <span className="muted small" title="Linked code">
            {c.filePath ? `${c.filePath.split("/").pop()}${c.line ? `:${c.line}` : ""}` : "—"}
          </span>
          <button
            className="link"
            disabled={!codeOnScreen}
            aria-describedby={codeLink.hintId}
            onClick={() => codeLink.link((code) => update(i, wholeLink(code)))}
            title="Link to the code currently on screen"
            aria-label={`Link chapter ${i + 1} to the code on screen`}
          >
            <Icon name="crosshair" size={14} />
          </button>
          <button className="link danger" onClick={() => setChapters((cs) => cs.filter((_, j) => j !== i))} title="Remove chapter" aria-label={`Remove chapter ${i + 1}`}>
            <Icon name="x" size={14} />
          </button>
        </div>
      ))}
      <SaveError error={save.error} what="chapters" />
      <div className="row-end">
        <button onClick={onCancel}>Cancel</button>
        <button
          className="primary"
          disabled={save.saving}
          onClick={() =>
            save.run(async () => {
              await api.setChapters(media.id, [...chapters].sort((a, b) => a.startSec - b.startSec));
              await onSaved();
            })
          }
        >
          {save.saving ? "Saving…" : "Save chapters"}
        </button>
      </div>
    </div>
  );
}

const EXAMPLE: DiagramStep[] = [
  { title: "Before", source: "flowchart LR\n  Client --> API\n  API --> DB[(Database)]" },
  { title: "Add a cache", caption: "Reads now check the cache first", source: "flowchart LR\n  Client --> API\n  API --> Cache\n  Cache -. miss .-> DB[(Database)]" },
];

function DiagramEditor({
  initial,
  sections,
  currentCode,
  codeOnScreen,
  onSave,
  onCancel,
}: {
  initial?: { title: string; steps: DiagramStep[] };
  sections: Section[];
  currentCode: Props["currentCode"];
  codeOnScreen: boolean;
  onSave: (title: string, steps: DiagramStep[]) => Promise<void>;
  onCancel: () => void;
}) {
  const [title, setTitle] = useState(initial?.title ?? "How it works");
  const [steps, setSteps] = useState<DiagramStep[]>(initial?.steps ?? EXAMPLE);
  const [i, setI] = useState(0);
  const [preview, setPreview] = useState(false);
  const save = useSave();
  const step = steps[i];
  const update = (c: Partial<DiagramStep>) => setSteps((s) => s.map((x, j) => (j === i ? { ...x, ...c } : x)));
  const codeLink = useCodeLink(currentCode, codeOnScreen);

  return (
    <div className="diagram-editor">
      <input className="title-input" aria-label="Diagram title" value={title} onChange={(e) => setTitle(e.target.value)} />
      <div className="steps-list" aria-label="Steps">
        {steps.map((s, j) => (
          <button key={j} className={j === i ? "active" : ""} aria-pressed={j === i} onClick={() => setI(j)}>
            {j + 1}. {s.title}
          </button>
        ))}
        <button
          aria-label="+ Step"
          onClick={() => {
            setSteps((s) => [...s.slice(0, i + 1), { ...step, title: `Step ${s.length + 1}`, caption: "" }, ...s.slice(i + 1)]);
            setI(i + 1);
          }}
        >
          <Icon name="plus" size={12} />
          Step
        </button>
      </div>
      {preview ? (
        <DiagramPlayer steps={steps} onFocus={() => {}} follow={false} />
      ) : (
        step && (
          <>
            <input aria-label="Step title" value={step.title} placeholder="Step title" onChange={(e) => update({ title: e.target.value })} />
            <input aria-label="Step caption" value={step.caption ?? ""} placeholder="Caption (optional)" onChange={(e) => update({ caption: e.target.value })} />
            <textarea className="code-input" aria-label="Mermaid source for this step" rows={8} value={step.source} onChange={(e) => update({ source: e.target.value })} spellCheck={false} />
            <p className="muted small">
              Each step is a complete <a href="https://mermaid.js.org/intro/" target="_blank" rel="noreferrer">Mermaid</a> diagram. Copy the previous step and add to it; new
              elements animate in.
            </p>
            <div className="row">
              <select aria-label="Section for this step" value={step.sectionKey ?? ""} onChange={(e) => update(wholeLink({ sectionKey: e.target.value || undefined }))}>
                <option value="">Link to section…</option>
                {sections.map((s) => (
                  <option key={s.key} value={s.key}>
                    {s.title}
                  </option>
                ))}
              </select>
              <button disabled={!codeOnScreen} aria-describedby={codeLink.hintId} onClick={() => codeLink.link((code) => update(wholeLink(code)))}>
                Link to code on screen
              </button>
              {codeLink.hint}
              {step.filePath && (
                <span className="muted small">
                  {step.filePath}
                  {step.line ? `:${step.line}` : ""}
                </span>
              )}
              <span className="spacer" />
              <input
                className="time"
                type="number"
                min="1"
                step="0.5"
                title="Seconds when auto-playing"
                aria-label="Seconds on this step when playing"
                value={step.duration ?? 3}
                onChange={(e) => update({ duration: Number(e.target.value) })}
              />
              <button
                className="link danger"
                disabled={steps.length < 2}
                onClick={() => {
                  setSteps((s) => s.filter((_, j) => j !== i));
                  setI(Math.max(0, i - 1));
                }}
              >
                Delete step
              </button>
            </div>
          </>
        )
      )}
      <SaveError error={save.error} what="diagram" />
      <div className="row-end">
        <button onClick={() => setPreview(!preview)}>{preview ? "Edit" : "Preview"}</button>
        <button onClick={onCancel}>Cancel</button>
        <button className="primary" disabled={save.saving} onClick={() => save.run(() => onSave(title, steps))}>
          {save.saving ? "Saving…" : "Save diagram"}
        </button>
      </div>
    </div>
  );
}
