import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";
import { api, uploadMedia, type Chapter, type DiagramStep, type Media, type Section } from "../lib/api";
import { bytes, clock } from "../lib/util";
import { CompareSlider } from "./CompareSlider";
import { DiagramPlayer } from "./DiagramPlayer";
import type { Focus } from "./DiffView";
import { VideoPlayer } from "./VideoPlayer";

type Props = {
  prId: number;
  media: Media[];
  sections: Section[];
  onFocus: (f: Focus) => void;
  storage: boolean;
  currentCode: () => { filePath?: string; line?: number; sectionKey?: string };
};

export function MediaPanel({ prId, media, sections, onFocus, storage, currentCode }: Props) {
  const qc = useQueryClient();
  const [selected, setSelected] = useState<number | null>(null);
  const [follow, setFollow] = useState(true);
  const [mode, setMode] = useState<"view" | "chapters" | "diagram" | "new-diagram" | "new-compare">("view");
  const [openGroups, setOpenGroups] = useState<Set<string>>(new Set());
  const [seekTo, setSeekTo] = useState<{ sec: number; nonce: number } | null>(null);
  const [uploads, setUploads] = useState<{ name: string; progress: number; error?: string }[]>([]);
  const fileInput = useRef<HTMLInputElement>(null);
  const invalidate = () => qc.invalidateQueries({ queryKey: ["media", prId] });

  const current = media.find((m) => m.id === selected) ?? media[0];
  useEffect(() => {
    if (current && current.id !== selected) setSelected(current.id);
  }, [current, selected]);

  const upload = async (file: Blob, name: string) => {
    const idx = uploads.length;
    setUploads((u) => [...u, { name, progress: 0 }]);
    try {
      const res = await uploadMedia(prId, file, name, "", (f) => setUploads((u) => u.map((x, i) => (i === idx ? { ...x, progress: f } : x))));
      setUploads((u) => u.filter((_, i) => i !== idx));
      invalidate();
      if (res[0]) setSelected(res[0].id);
    } catch (e) {
      setUploads((u) => u.map((x, i) => (i === idx ? { ...x, error: String((e as Error).message) } : x)));
    }
  };

  const del = useMutation({
    mutationFn: (id: number) => api.deleteMedia(id),
    onSuccess: () => {
      setSelected(null);
      invalidate();
    },
  });
  const rebase = useMutation({ mutationFn: (id: number) => api.updateMedia(id, { rebase: true }), onSuccess: invalidate });

  const select = (m: Media) => {
    setSelected(m.id);
    setSeekTo(null);
    setMode("view");
  };
  const toggleGroup = (g: string) =>
    setOpenGroups((s) => {
      const n = new Set(s);
      if (n.has(g)) n.delete(g);
      else n.add(g);
      return n;
    });
  const tab = (m: Media) => (
    <button key={m.id} className={`media-tab ${current?.id === m.id ? "active" : ""}`} onClick={() => select(m)}>
      {icon(m.kind)} {m.title}
      {m.stale && <span className="warn-dot" title="Code changed since this was attached" />}
    </button>
  );
  const images = media.filter((m) => m.kind === "image" && m.status === "ready");

  return (
    <div
      className="media-panel"
      onDragOver={(e) => e.preventDefault()}
      onDrop={(e) => {
        e.preventDefault();
        if (!storage) return;
        for (const f of Array.from(e.dataTransfer.files)) upload(f, f.name);
      }}
    >
      <div className="media-tabs">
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
                {openGroups.has(g.name) ? "▾" : "▸"} {g.name} <span className="count">{g.items.length}</span>
                {g.items.some((m) => m.stale) && <span className="warn-dot" title="Code changed since some of these were attached" />}
              </button>
              {openGroups.has(g.name) && <div className="media-group-items">{g.items.map(tab)}</div>}
            </div>
          ),
        )}
        <div className="media-add">
          <button disabled={!storage} title={storage ? "" : "Configure S3 storage to enable uploads"} onClick={() => fileInput.current?.click()}>
            Upload
          </button>
          <Recorder disabled={!storage} onDone={(blob) => upload(blob, `recording-${new Date().toISOString().replace(/[:.]/g, "-")}.webm`)} />
          <button onClick={() => setMode("new-diagram")}>New diagram</button>
          {images.length >= 2 && <button onClick={() => setMode("new-compare")}>Compare</button>}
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
      </div>

      {uploads.map((u, i) => (
        <div key={i} className="upload">
          {u.name} · {u.error ? <span className="warn">{u.error}</span> : `${Math.round(u.progress * 100)}%`}
          <div className="bar" style={{ width: `${u.progress * 100}%` }} />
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
            invalidate();
            setSelected(m.id);
            setMode("view");
          }}
        />
      )}

      {mode === "new-diagram" && (
        <DiagramEditor
          sections={sections}
          currentCode={currentCode}
          onCancel={() => setMode("view")}
          onSave={async (title, steps) => {
            const m = await api.createDiagram(prId, title, steps);
            invalidate();
            setSelected(m.id);
            setMode("view");
          }}
        />
      )}

      {mode !== "new-diagram" && mode !== "new-compare" && !current && (
        <div className="empty">
          <p>
            <strong>Show, don't tell.</strong> Record your screen, drop a video or image here, or build a step-by-step diagram.
          </p>
          <p className="muted small">Add chapters to a video to link each part to the code it talks about.</p>
          {!storage && <p className="warn small">Object storage isn't configured, so uploads are disabled. Diagrams still work.</p>}
        </div>
      )}

      {mode !== "new-diagram" && mode !== "new-compare" && current && (
        <div className="media-body">
          {current.stale && (
            <div className="stale">
              Code changed since this was attached: {current.staleFiles?.slice(0, 3).join(", ")}
              {(current.staleFiles?.length ?? 0) > 3 && ` +${current.staleFiles!.length - 3} more`}
              <button className="link" onClick={() => rebase.mutate(current.id)}>
                Still accurate
              </button>
            </div>
          )}
          {current.status === "processing" && <div className="processing">Processing video… it will appear here when ready.</div>}
          {current.status === "failed" && <div className="warn">Processing failed: {current.error}</div>}

          {current.kind === "video" && current.status === "ready" && mode !== "chapters" && (
            <VideoPlayer key={current.id} media={current} follow={follow} onFocus={onFocus} seekTo={seekTo} />
          )}
          {current.kind === "video" && current.status === "ready" && mode === "chapters" && (
            <ChapterEditor media={current} sections={sections} currentCode={currentCode} onDone={() => (setMode("view"), invalidate())} />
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
              initial={{ title: current.title, steps: current.diagram.steps }}
              sections={sections}
              currentCode={currentCode}
              onCancel={() => setMode("view")}
              onSave={async (title, steps) => {
                await api.updateMedia(current.id, { title, steps });
                invalidate();
                setMode("view");
              }}
            />
          )}

          <div className="media-meta">
            <label className="check">
              <input type="checkbox" checked={follow} onChange={(e) => setFollow(e.target.checked)} /> Follow along in code
            </label>
            <span className="muted small">
              {current.size > 0 && bytes(current.size)}
              {current.duration > 0 && ` · ${clock(current.duration)}`}
              {current.group && ` · ${current.group}`}
              {current.headSha && ` · ${current.headSha.slice(0, 7)}`}
            </span>
            <span className="spacer" />
            {current.kind === "video" && current.status === "ready" && (
              <button className="link" onClick={() => setMode(mode === "chapters" ? "view" : "chapters")}>
                {mode === "chapters" ? "Done" : "Edit chapters"}
              </button>
            )}
            {current.kind === "diagram" && (
              <button className="link" onClick={() => setMode(mode === "diagram" ? "view" : "diagram")}>
                {mode === "diagram" ? "Cancel" : "Edit"}
              </button>
            )}
            <button className="link danger" onClick={() => confirm(`Remove "${current.title}"?`) && del.mutate(current.id)}>
              Remove
            </button>
          </div>
        </div>
      )}
    </div>
  );
}

function icon(kind: Media["kind"]) {
  return { video: "▶", image: "▣", diagram: "◇", html: "⟨⟩", compare: "◧" }[kind];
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
      <input type="search" placeholder="Search what was said in videos…" value={text} onChange={(e) => setText(e.target.value)} />
      {q !== "" && hits.data && (
        <ul className="search-hits">
          {hits.data.length === 0 && <li className="muted small">No matches</li>}
          {hits.data.map((h, i) => (
            <li key={i} onClick={() => onPick(h.mediaId, h.start)}>
              <span className="muted">
                {h.title} · {clock(h.start)}
              </span>{" "}
              {h.text}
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
  const [before, setBefore] = useState(images[0].id);
  const [after, setAfter] = useState(images[1].id);
  const [title, setTitle] = useState("");
  const [error, setError] = useState("");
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
      <input className="title-input" placeholder="Title (optional)" value={title} onChange={(e) => setTitle(e.target.value)} />
      {pick(before, setBefore, "Before")}
      {pick(after, setAfter, "After")}
      {error && <p className="warn small">{error}</p>}
      <div className="row-end">
        <button onClick={onCancel}>Cancel</button>
        <button
          className="primary"
          disabled={before === after}
          onClick={() => onSave(before, after, title).catch((e) => setError(String((e as Error).message)))}
        >
          Create comparison
        </button>
      </div>
    </div>
  );
}

// Records screen (+ optional mic) in the browser and uploads the result as a walkthrough video.
function Recorder({ onDone, disabled }: { onDone: (b: Blob) => void; disabled: boolean }) {
  const [rec, setRec] = useState<MediaRecorder | null>(null);
  const [secs, setSecs] = useState(0);
  useEffect(() => {
    if (!rec) return;
    const t = setInterval(() => setSecs((s) => s + 1), 1000);
    return () => clearInterval(t);
  }, [rec]);

  const start = async () => {
    try {
      const screen = await navigator.mediaDevices.getDisplayMedia({ video: { frameRate: 30 }, audio: true });
      const tracks = [...screen.getTracks()];
      try {
        const mic = await navigator.mediaDevices.getUserMedia({ audio: true });
        tracks.push(...mic.getAudioTracks());
      } catch {
        // Recording without narration is still useful.
      }
      const stream = new MediaStream(tracks);
      const mime = ["video/webm;codecs=vp9,opus", "video/webm;codecs=vp8,opus", "video/webm"].find((m) => MediaRecorder.isTypeSupported(m));
      const r = new MediaRecorder(stream, mime ? { mimeType: mime } : undefined);
      const chunks: Blob[] = [];
      r.ondataavailable = (e) => e.data.size && chunks.push(e.data);
      r.onstop = () => {
        tracks.forEach((t) => t.stop());
        setRec(null);
        onDone(new Blob(chunks, { type: "video/webm" }));
      };
      screen.getVideoTracks()[0].addEventListener("ended", () => r.state === "recording" && r.stop());
      r.start(1000);
      setSecs(0);
      setRec(r);
    } catch {
      // User cancelled the picker.
    }
  };

  if (rec)
    return (
      <button className="recording" onClick={() => rec.stop()}>
        ● Stop {clock(secs)}
      </button>
    );
  return (
    <button disabled={disabled} onClick={start}>
      Record
    </button>
  );
}

function ChapterEditor({
  media,
  sections,
  currentCode,
  onDone,
}: {
  media: Media;
  sections: Section[];
  currentCode: Props["currentCode"];
  onDone: () => void;
}) {
  const video = useRef<HTMLVideoElement>(null);
  const [chapters, setChapters] = useState<Chapter[]>(media.chapters);
  const [saving, setSaving] = useState(false);
  const update = (i: number, c: Partial<Chapter>) => setChapters((cs) => cs.map((x, j) => (j === i ? { ...x, ...c } : x)));

  const add = () => {
    const t = video.current?.currentTime ?? 0;
    const code = currentCode();
    const sec = sections.find((s) => s.key === code.sectionKey);
    setChapters((cs) =>
      [...cs, { startSec: Math.round(t * 10) / 10, title: sec?.title ?? `Chapter ${cs.length + 1}`, ...code }].sort((a, b) => a.startSec - b.startSec),
    );
  };

  return (
    <div className="chapter-editor">
      <video ref={video} src={media.url} poster={media.posterUrl} controls preload="metadata" />
      <p className="muted small">Pause where a topic starts and scroll the diff to the code being discussed, then click “Add chapter here”.</p>
      <button onClick={add}>+ Add chapter here</button>
      {chapters.map((c, i) => (
        <div key={i} className="chapter-edit">
          <input className="time" type="number" step="0.1" min="0" value={c.startSec} onChange={(e) => update(i, { startSec: Number(e.target.value) })} />
          <input value={c.title} onChange={(e) => update(i, { title: e.target.value })} />
          <select value={c.sectionKey ?? ""} onChange={(e) => update(i, { sectionKey: e.target.value || undefined })}>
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
          <button className="link" onClick={() => update(i, currentCode())} title="Link to the code currently on screen">
            ⌖
          </button>
          <button className="link danger" onClick={() => setChapters((cs) => cs.filter((_, j) => j !== i))}>
            ✕
          </button>
        </div>
      ))}
      <div className="row-end">
        <button
          className="primary"
          disabled={saving}
          onClick={async () => {
            setSaving(true);
            await api.setChapters(media.id, [...chapters].sort((a, b) => a.startSec - b.startSec));
            setSaving(false);
            onDone();
          }}
        >
          Save chapters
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
  onSave,
  onCancel,
}: {
  initial?: { title: string; steps: DiagramStep[] };
  sections: Section[];
  currentCode: Props["currentCode"];
  onSave: (title: string, steps: DiagramStep[]) => Promise<void>;
  onCancel: () => void;
}) {
  const [title, setTitle] = useState(initial?.title ?? "How it works");
  const [steps, setSteps] = useState<DiagramStep[]>(initial?.steps ?? EXAMPLE);
  const [i, setI] = useState(0);
  const [preview, setPreview] = useState(false);
  const step = steps[i];
  const update = (c: Partial<DiagramStep>) => setSteps((s) => s.map((x, j) => (j === i ? { ...x, ...c } : x)));

  return (
    <div className="diagram-editor">
      <input className="title-input" value={title} onChange={(e) => setTitle(e.target.value)} />
      <div className="steps-list">
        {steps.map((s, j) => (
          <button key={j} className={j === i ? "active" : ""} onClick={() => setI(j)}>
            {j + 1}. {s.title}
          </button>
        ))}
        <button
          onClick={() => {
            setSteps((s) => [...s.slice(0, i + 1), { ...step, title: `Step ${s.length + 1}`, caption: "" }, ...s.slice(i + 1)]);
            setI(i + 1);
          }}
        >
          + Step
        </button>
      </div>
      {preview ? (
        <DiagramPlayer steps={steps} onFocus={() => {}} follow={false} />
      ) : (
        step && (
          <>
            <input value={step.title} placeholder="Step title" onChange={(e) => update({ title: e.target.value })} />
            <input value={step.caption ?? ""} placeholder="Caption (optional)" onChange={(e) => update({ caption: e.target.value })} />
            <textarea className="code-input" rows={8} value={step.source} onChange={(e) => update({ source: e.target.value })} spellCheck={false} />
            <p className="muted small">
              Each step is a complete <a href="https://mermaid.js.org/intro/" target="_blank" rel="noreferrer">Mermaid</a> diagram. Copy the previous step and add to it; new
              elements animate in.
            </p>
            <div className="row">
              <select value={step.sectionKey ?? ""} onChange={(e) => update({ sectionKey: e.target.value || undefined })}>
                <option value="">Link to section…</option>
                {sections.map((s) => (
                  <option key={s.key} value={s.key}>
                    {s.title}
                  </option>
                ))}
              </select>
              <button onClick={() => update(currentCode())}>Link to code on screen</button>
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
      <div className="row-end">
        <button onClick={() => setPreview(!preview)}>{preview ? "Edit" : "Preview"}</button>
        <button onClick={onCancel}>Cancel</button>
        <button className="primary" onClick={() => onSave(title, steps)}>
          Save diagram
        </button>
      </div>
    </div>
  );
}
