import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate } from "@tanstack/react-router";
import { useMemo, useRef, useState } from "react";
import { api, type Proposal, type Range, type Section } from "../lib/api";
import { useHunkLines } from "../lib/hunks";
import { ago, markdown, short, useKey } from "../lib/util";
import { CommentView, DiffView, type DiffViewHandle, type Focus } from "../components/DiffView";
import { MediaPanel } from "../components/MediaPanel";
import { WalkthroughEditor, draftFrom, type DraftSection } from "../components/WalkthroughEditor";
import { ReviewBar } from "../components/ReviewBar";
import { StackBar } from "../components/StackBar";
import { CommentProvider, useCommentActions, useCommentCtx } from "../lib/comments";
import { LabelChip, MetaPanel } from "../components/MetaPanel";

export function PRPage({ id, since }: { id: number; since?: string }) {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const range: Range = useMemo(() => ({ since }), [since]);
  const rangeKey = since ?? "full";

  const me = useQuery({ queryKey: ["me"], queryFn: api.me, staleTime: Infinity });
  const pr = useQuery({ queryKey: ["pr", id], queryFn: () => api.pr(id) });
  const head = pr.data?.headSha;
  const manifest = useQuery({ queryKey: ["diff", id, head, rangeKey], queryFn: () => api.diff(id, range), enabled: !!head, staleTime: Infinity });
  const wt = useQuery({ queryKey: ["walkthrough", id, head, rangeKey], queryFn: () => api.walkthrough(id, range), enabled: !!head });
  const comments = useQuery({ queryKey: ["comments", id], queryFn: () => api.comments(id) });
  const media = useQuery({ queryKey: ["media", id], queryFn: () => api.media(id) });
  const status = useQuery({ queryKey: ["status", id], queryFn: () => api.status(id), enabled: !!head });
  const proposals = useQuery({ queryKey: ["proposals", id], queryFn: () => api.proposals(id) });
  const annotations = useMemo(() => (status.data?.checks ?? []).flatMap((c) => c.annotations ?? []), [status.data]);
  const { lines, request } = useHunkLines(id, range, `${head}:${rangeKey}`);

  const [focus, setFocus] = useState<Focus | null>(null);
  const [activeSection, setActiveSection] = useState<string>("");
  const [editing, setEditing] = useState<DraftSection[] | null>(null);
  // A proposal being previewed, or the one the current edit started from (dismissed on save).
  const [previewId, setPreviewId] = useState<number | null>(null);
  const [editingFrom, setEditingFrom] = useState<number | null>(null);
  const [tab, setTab] = useState<"media" | "overview" | "conversation">("media");
  const [optimisticViewed, setOptimisticViewed] = useState<Map<string, boolean>>(() => new Map());
  const diffRef = useRef<DiffViewHandle>(null);

  const viewed = useMemo(() => {
    const s = new Set(wt.data?.viewed ?? []);
    optimisticViewed.forEach((v, k) => (v ? s.add(k) : s.delete(k)));
    return s;
  }, [wt.data, optimisticViewed]);

  const previewing = since ? undefined : proposals.data?.find((x) => x.id === previewId);
  // While editing or previewing a proposal, the diff renders the draft so authors see that reading order.
  const draft = editing ?? (previewing ? proposalDraft(previewing) : null);
  const sections: Section[] = useMemo(() => {
    if (!draft || !manifest.data) return wt.data?.sections ?? [];
    const fileOf = new Map<string, string>();
    for (const f of manifest.data.files) {
      for (const h of f.hunks) fileOf.set(h.id, f.path);
      if (!f.hunks.length) fileOf.set(`file:${f.path}`, f.path);
    }
    const used = new Set(draft.flatMap((s) => s.hunks));
    const rest = [...fileOf.keys()].filter((h) => !used.has(h));
    const ref = (h: string) => ({ file: fileOf.get(h)!, hunkId: h });
    const out: Section[] = draft.map((s) => ({ key: s.key, id: s.id, title: s.title, body: s.body, auto: false, hunks: s.hunks.filter((h) => fileOf.has(h)).map(ref) }));
    if (rest.length) out.push({ key: "auto:unassigned", title: "Other changes", body: "", auto: true, hunks: rest.map(ref) });
    return out;
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [editing, previewing, wt.data, manifest.data]);

  const setViewedM = useMutation({
    mutationFn: ({ ids, v }: { ids: string[]; v: boolean }) => api.setViewed(id, ids, v),
    onMutate: ({ ids, v }) => setOptimisticViewed((m) => new Map([...m, ...ids.map((i) => [i, v] as const)])),
  });
  const addComment = useMutation({
    mutationFn: (c: Parameters<typeof api.addComment>[1]) => api.addComment(id, c),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["comments", id] }),
  });
  const reply = useMutation({
    mutationFn: ({ parentId, body }: { parentId: number; body: string }) => api.addComment(id, { body, parentId }),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["comments", id] }),
  });
  const delPending = useMutation({
    mutationFn: (cid: number) => api.deleteComment(cid),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["comments", id] }),
  });
  const resolve = useMutation({
    mutationFn: ({ cid, r }: { cid: number; r: boolean }) => api.resolveComment(cid, r),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["comments", id] }),
  });
  const saveWt = useMutation({
    mutationFn: async (d: DraftSection[]) => {
      await api.saveWalkthrough(id, d.map((s) => ({ id: s.id, title: s.title, body: s.body, hunks: s.hunks })));
      if (editingFrom !== null) await api.dismissProposal(id, editingFrom).catch(() => {});
    },
    onSuccess: () => {
      setEditing(null);
      setEditingFrom(null);
      qc.invalidateQueries({ queryKey: ["walkthrough", id] });
      qc.invalidateQueries({ queryKey: ["proposals", id] });
    },
  });
  const acceptProposal = useMutation({
    mutationFn: (pid: number) => api.acceptProposal(id, pid),
    onSuccess: () => {
      setPreviewId(null);
      qc.invalidateQueries({ queryKey: ["walkthrough", id] });
      qc.invalidateQueries({ queryKey: ["proposals", id] });
    },
  });
  const dismissProposal = useMutation({
    mutationFn: (pid: number) => api.dismissProposal(id, pid),
    onSuccess: () => {
      setPreviewId(null);
      qc.invalidateQueries({ queryKey: ["proposals", id] });
    },
  });
  const refresh = useMutation({ mutationFn: () => api.refreshPR(id), onSuccess: () => qc.invalidateQueries({ queryKey: ["pr", id] }) });
  const publish = useMutation({ mutationFn: () => api.publishPR(id), onSuccess: () => qc.invalidateQueries({ queryKey: ["pr", id] }) });
  const reviewed = useMutation({ mutationFn: () => api.markReviewed(id), onSuccess: () => qc.invalidateQueries({ queryKey: ["pr", id] }) });

  useKey(
    (e) => {
      if (e.key === "j") diffRef.current?.next("hunk", 1);
      else if (e.key === "k") diffRef.current?.next("hunk", -1);
      else if (e.key === "n") diffRef.current?.next("section", 1);
      else if (e.key === "p") diffRef.current?.next("section", -1);
      else if (e.key === "v") diffRef.current?.toggleViewedCurrent();
      else return;
      e.preventDefault();
    },
    [],
  );

  if (pr.isLoading) return <div className="loading">Loading…</div>;
  if (pr.error) return <div className="error">{String(pr.error.message)}</div>;
  const p = pr.data!;
  const sinceRev = since ? p.revisions?.find((r) => r.headSha === since) : undefined;
  const canSinceLast = p.lastReviewed && p.lastReviewed !== p.headSha && !since;

  // Hunk IDs hash content, so these totals stay meaningful across pushes.
  const allHunks = sections.flatMap((s) => s.hunks.map((h) => h.hunkId));
  const viewedCount = allHunks.filter((h) => viewed.has(h)).length;

  const currentCode = () => {
    const sec = sections.find((s) => s.key === activeSection);
    return { sectionKey: activeSection || undefined, filePath: sec?.hunks[0]?.file };
  };

  const meLogin = me.data?.user ?? "";
  const isAuthor = meLogin.toLowerCase() === p.author.toLowerCase();
  return (
    <CommentProvider prId={id} me={meLogin} isAuthor={isAuthor} canApply={(isAuthor || !!me.data?.github) && p.state === "open" && !since}>
    <BatchBar />
    <div className="pr-page">
      <header className="pr-header">
        <div className="pr-title-row">
          <Link to="/" className="muted">
            ← PRs
          </Link>
          <h1>{p.title}</h1>
          <span className={`state state-${p.draft && p.state === "open" ? "draft" : p.state}`}>{p.draft && p.state === "open" ? "draft" : p.state}</span>
          {p.meta.labels.map((l) => (
            <LabelChip key={l.name} l={l} />
          ))}
        </div>
        <div className="pr-meta">
          <span>
            <strong>@{p.author}</strong> wants to merge <code>{p.headRef.replace(/^refs\/pull\/(\d+)\/head$/, "PR #$1")}</code> into <code>{p.baseRef}</code> in{" "}
            <strong>{p.repo}</strong>
          </span>
          <span className="muted">
            · head {short(p.headSha)} · updated {ago(p.updatedAt)}
          </span>
          {p.githubUrl ? (
            <a href={p.githubUrl} target="_blank" rel="noreferrer">
              GitHub #{p.githubNumber} ↗
            </a>
          ) : (
            me.data?.github && (
              <button className="primary small" onClick={() => publish.mutate()} disabled={publish.isPending}>
                {publish.isPending ? "Opening…" : "Open on GitHub"}
              </button>
            )
          )}
          {publish.error && <span className="warn">{publish.error.message}</span>}
          <span className="spacer" />
          <select
            value={since ?? ""}
            onChange={(e) => navigate({ to: "/prs/$id", params: { id: String(id) }, search: e.target.value ? { since: e.target.value } : {} })}
            title="Compare against an earlier push"
          >
            <option value="">All changes</option>
            {(p.revisions ?? [])
              .filter((r) => r.headSha !== p.headSha)
              .reverse()
              .map((r) => (
                <option key={r.headSha} value={r.headSha}>
                  Since {short(r.headSha)} ({ago(r.seenAt)}){r.headSha === p.lastReviewed ? " · your last review" : ""}
                </option>
              ))}
          </select>
          {canSinceLast && (
            <button onClick={() => navigate({ to: "/prs/$id", params: { id: String(id) }, search: { since: p.lastReviewed } })}>
              Changes since your review
            </button>
          )}
          <button onClick={() => refresh.mutate()} disabled={refresh.isPending} title="Fetch the latest pushes">
            {refresh.isPending ? "Fetching…" : "Refresh"}
          </button>
          <button onClick={() => reviewed.mutate()} disabled={p.lastReviewed === p.headSha} title="Remember this head as reviewed">
            {p.lastReviewed === p.headSha ? "Reviewed ✓" : "Mark reviewed"}
          </button>
        </div>
        <ReviewBar pr={p} me={me.data?.user ?? ""} comments={comments.data ?? []} />
        <StackBar prId={id} headSha={p.headSha} />
        {sinceRev && (
          <div className="since-banner">
            Showing changes since {short(sinceRev.headSha)}, including any force-pushes. <Link to="/prs/$id" params={{ id: String(id) }}>Show all changes</Link>
          </div>
        )}
      </header>

      <div className="pr-body">
        <nav className="outline">
          <div className="outline-head">
            <strong>Walkthrough</strong>
            {wt.data?.mode === "auto" && !draft && <span className="tag" title="Ordered automatically: data model → logic → API → UI → tests">auto</span>}
            <span className="spacer" />
            {!editing && !since && !previewing && (
              <button className="link" onClick={() => setEditing(draftFrom(wt.data?.sections ?? []))}>
                Edit
              </button>
            )}
          </div>
          {!editing && !since &&
            (proposals.data ?? []).map((x) => (
              <ProposalBanner
                key={x.id}
                proposal={x}
                previewing={previewing?.id === x.id}
                busy={acceptProposal.isPending || dismissProposal.isPending}
                error={(acceptProposal.variables === x.id && acceptProposal.error?.message) || (dismissProposal.variables === x.id && dismissProposal.error?.message) || ""}
                onPreview={() => setPreviewId(previewing?.id === x.id ? null : x.id)}
                onAccept={() => acceptProposal.mutate(x.id)}
                onDismiss={() => dismissProposal.mutate(x.id)}
                onEdit={() => {
                  setPreviewId(null);
                  setEditingFrom(x.id);
                  setEditing(proposalDraft(x));
                }}
              />
            ))}
          <div className="progress" title={`${viewedCount}/${allHunks.length} hunks viewed`}>
            <div style={{ width: `${allHunks.length ? (viewedCount / allHunks.length) * 100 : 0}%` }} />
          </div>
          {editing && manifest.data ? (
            <WalkthroughEditor
              manifest={manifest.data}
              draft={editing}
              setDraft={setEditing}
              saving={saveWt.isPending}
              onCancel={() => {
                setEditing(null);
                setEditingFrom(null);
              }}
              onSave={() => saveWt.mutate(editing)}
            />
          ) : (
            <>
              <ol className="outline-list">
                {sections.map((s) => {
                  const ids = s.hunks.map((h) => h.hunkId);
                  const done = ids.filter((h) => viewed.has(h)).length;
                  const files = [...new Set(s.hunks.map((h) => h.file))];
                  return (
                    <li key={s.key} className={`${s.key === activeSection ? "active" : ""} ${done === ids.length && ids.length ? "done" : ""}`}>
                      <button className="outline-section" onClick={() => setFocus({ sectionKey: s.key })}>
                        <span>{s.title}</span>
                        <span className="muted small">
                          {done}/{ids.length}
                        </span>
                      </button>
                      {s.key === activeSection && (
                        <ul className="outline-files">
                          {files.map((f) => (
                            <li key={f}>
                              <button className="link" onClick={() => setFocus({ filePath: f })} title={f}>
                                {f.split("/").pop()}
                              </button>
                            </li>
                          ))}
                        </ul>
                      )}
                    </li>
                  );
                })}
              </ol>
              {(wt.data?.orphaned ?? 0) > 0 && (
                <p className="warn small">
                  {wt.data!.orphaned} assigned hunk{wt.data!.orphaned > 1 ? "s" : ""} changed after the walkthrough was written.{" "}
                  {wt.data!.remapped > 0 ? "The new versions were kept in the same sections; worth re-reading." : "The new versions are in “Other changes”."}
                </p>
              )}
              <p className="muted small keys">
                <kbd>j</kbd>/<kbd>k</kbd> hunk · <kbd>n</kbd>/<kbd>p</kbd> section · <kbd>v</kbd> viewed
              </p>
            </>
          )}
        </nav>

        <main className="diff-pane">
          {manifest.isLoading && <div className="loading">Computing diff…</div>}
          {manifest.error && <div className="error">{String(manifest.error.message)}</div>}
          {manifest.data && manifest.data.files.length === 0 && <div className="empty">No changes in this range.</div>}
          {manifest.data && manifest.data.files.length > 0 && (
            <DiffView
              ref={diffRef}
              prId={id}
              headSha={p.headSha}
              baseSha={p.mergeBase}
              manifest={manifest.data}
              sections={sections}
              lines={lines}
              requestLines={request}
              viewed={viewed}
              onViewed={(ids, v) => setViewedM.mutate({ ids, v })}
              comments={comments.data ?? []}
              onComment={async (c) => {
                await addComment.mutateAsync(c);
              }}
              onReply={async (parentId, body) => {
                await reply.mutateAsync({ parentId, body });
              }}
              onResolve={(cid, r) => resolve.mutate({ cid, r })}
              onDeletePending={(cid) => delPending.mutate(cid)}
              annotations={since ? [] : annotations}
              me={me.data?.user ?? ""}
              focus={focus}
              onActiveSection={setActiveSection}
              canComment={!since}
              editing={
                editing
                  ? {
                      sectionOptions: [...editing.map((s) => ({ key: s.key, title: s.title })), { key: "auto:unassigned", title: "Other changes" }],
                      assign: (hid, key) =>
                        setEditing(editing.map((s) => ({ ...s, hunks: s.key === key ? [...s.hunks.filter((h) => h !== hid), hid] : s.hunks.filter((h) => h !== hid) }))),
                    }
                  : undefined
              }
            />
          )}
        </main>

        <aside className="side">
          <div className="tabs">
            <button className={tab === "media" ? "active" : ""} onClick={() => setTab("media")}>
              Media {media.data?.length ? `(${media.data.length})` : ""}
            </button>
            <button className={tab === "overview" ? "active" : ""} onClick={() => setTab("overview")}>
              Overview
            </button>
            <button className={tab === "conversation" ? "active" : ""} onClick={() => setTab("conversation")}>
              Conversation {comments.data?.length ? `(${comments.data.length})` : ""}
            </button>
          </div>
          {tab === "media" && (
            <MediaPanel
              prId={id}
              media={media.data ?? []}
              sections={sections}
              storage={!!me.data?.storage}
              onFocus={(f) => setFocus({ ...f })}
              currentCode={currentCode}
            />
          )}
          {tab === "overview" && (
            <>
              <MetaPanel pr={p} canEdit={!!me.data?.github} />
              <Overview id={id} />
            </>
          )}
          {tab === "conversation" && (
            <Conversation
              id={id}
              comments={comments.data ?? []}
              onJump={(c) => setFocus({ filePath: c.filePath, line: c.line, hunkId: c.hunkId })}
              onResolve={(cid, r) => resolve.mutate({ cid, r })}
              github={!!p.githubNumber}
            />
          )}
        </aside>
      </div>
    </div>
    </CommentProvider>
  );
}

function proposalDraft(p: Proposal): DraftSection[] {
  return p.sections.map((s, i) => ({ key: `p${p.id}:${i}`, title: s.title, body: s.body ?? "", hunks: s.hunks }));
}

function ProposalBanner({
  proposal: x,
  previewing,
  busy,
  error,
  onPreview,
  onAccept,
  onDismiss,
  onEdit,
}: {
  proposal: Proposal;
  previewing: boolean;
  busy: boolean;
  error: string;
  onPreview: () => void;
  onAccept: () => void;
  onDismiss: () => void;
  onEdit: () => void;
}) {
  return (
    <div className={`proposal-banner ${previewing ? "active" : ""}`}>
      <div>
        <strong>@{x.author}</strong> proposed a walkthrough <span className="muted small">· {ago(x.createdAt)}</span>
      </div>
      {x.rationale && <div className="md small" dangerouslySetInnerHTML={{ __html: markdown(x.rationale) }} />}
      {x.stale && <div className="warn small">Made before the latest push; changed hunks will land in “Other changes”.</div>}
      {previewing && <div className="muted small">Previewing: the outline and diff show this proposal.</div>}
      <div className="row">
        <button className="small" onClick={onPreview}>
          {previewing ? "Exit preview" : "Preview"}
        </button>
        <button className="small primary" onClick={onAccept} disabled={busy} title="Replace the walkthrough with this proposal">
          Accept
        </button>
        <button className="link small" onClick={onEdit} title="Open it in the editor before saving">
          Edit
        </button>
        <span className="spacer" />
        <button className="link danger small" onClick={onDismiss} disabled={busy}>
          Dismiss
        </button>
      </div>
      {error && <div className="warn small">{error}</div>}
    </div>
  );
}

function Overview({ id }: { id: number }) {
  const qc = useQueryClient();
  const pr = useQuery({ queryKey: ["pr", id], queryFn: () => api.pr(id) });
  const [edit, setEdit] = useState<{ title: string; body: string } | null>(null);
  const save = useMutation({
    mutationFn: (v: { title: string; body: string }) => api.updatePR(id, v),
    onSuccess: () => {
      setEdit(null);
      qc.invalidateQueries({ queryKey: ["pr", id] });
    },
  });
  const p = pr.data;
  if (!p) return null;
  return (
    <div className="overview">
      {edit ? (
        <>
          <input className="title-input" value={edit.title} onChange={(e) => setEdit({ ...edit, title: e.target.value })} />
          <textarea rows={12} value={edit.body} onChange={(e) => setEdit({ ...edit, body: e.target.value })} />
          <div className="row-end">
            <button onClick={() => setEdit(null)}>Cancel</button>
            <button className="primary" onClick={() => save.mutate(edit)} disabled={save.isPending}>
              Save
            </button>
          </div>
        </>
      ) : (
        <>
          <div className="row">
            <strong>Description</strong>
            <span className="spacer" />
            <button className="link" onClick={() => setEdit({ title: p.title, body: p.body })}>
              Edit
            </button>
          </div>
          {p.body ? <div className="md" dangerouslySetInnerHTML={{ __html: markdown(p.body) }} /> : <p className="muted">No description.</p>}
        </>
      )}
      {p.stats && (
        <p className="muted small">
          {p.stats.files} files · <span className="add">+{p.stats.adds}</span> <span className="del">−{p.stats.dels}</span>
        </p>
      )}
      <strong>Commits ({p.commits?.length ?? 0})</strong>
      <ul className="commits">
        {(p.commits ?? []).map((c) => (
          <li key={c.sha}>
            <code>{short(c.sha)}</code> {c.subject} <span className="muted small">· {c.author}</span>
          </li>
        ))}
      </ul>
    </div>
  );
}

function Conversation({
  id,
  comments,
  onJump,
  onResolve,
  github,
}: {
  id: number;
  comments: import("../lib/api").Comment[];
  onJump: (c: import("../lib/api").Comment) => void;
  onResolve: (cid: number, r: boolean) => void;
  github: boolean;
}) {
  const qc = useQueryClient();
  const [body, setBody] = useState("");
  const reviews = useQuery({ queryKey: ["reviews", id], queryFn: () => api.reviews(id) });
  const add = useMutation({
    mutationFn: () => api.addComment(id, { body }),
    onSuccess: () => {
      setBody("");
      qc.invalidateQueries({ queryKey: ["comments", id] });
    },
  });
  const sync = useMutation({
    mutationFn: () => api.syncComments(id),
    onSuccess: () => {
      qc.invalidateQueries({ queryKey: ["comments", id] });
      qc.invalidateQueries({ queryKey: ["reviews", id] });
    },
  });
  const published = comments.filter((c) => !c.pending);
  const roots = published.filter((c) => !c.parentId);
  const open = roots.filter((c) => !c.resolved && c.filePath);
  type Item = { at: string; kind: "comment"; c: (typeof comments)[number] } | { at: string; kind: "review"; r: import("../lib/api").Review };
  const items: Item[] = [
    ...roots.map((c) => ({ at: c.createdAt, kind: "comment" as const, c })),
    ...(reviews.data ?? []).map((r) => ({ at: r.submittedAt, kind: "review" as const, r })),
  ].sort((a, b) => a.at.localeCompare(b.at));
  return (
    <div className="conversation">
      <div className="row">
        <span className="muted small">{open.length} unresolved thread{open.length === 1 ? "" : "s"}</span>
        <span className="spacer" />
        {github && (
          <button className="link" onClick={() => sync.mutate()} disabled={sync.isPending}>
            {sync.isPending ? "Syncing…" : "Pull from GitHub"}
          </button>
        )}
      </div>
      {items.map((it) =>
        it.kind === "review" ? (
          <div key={`r${it.r.id}`} className={`review-item rv-${it.r.state.toLowerCase()}`}>
            <strong>@{it.r.author}</strong> {reviewVerb(it.r.state)} <span className="muted small">{ago(it.r.submittedAt)} · {short(it.r.commitSha)}</span>
            {it.r.body && <div className="md" dangerouslySetInnerHTML={{ __html: markdown(it.r.body) }} />}
          </div>
        ) : (
          <div key={it.c.id} className={`conv-item ${it.c.resolved ? "resolved" : ""}`}>
            {it.c.filePath && (
              <button className="link small" onClick={() => onJump(it.c)}>
                {it.c.filePath}
                {it.c.line ? `:${it.c.line}` : ""}
              </button>
            )}
            <CommentView c={it.c} onResolve={it.c.filePath ? onResolve : undefined} />
            {published
              .filter((r) => r.parentId === it.c.id)
              .map((r) => (
                <div key={r.id} className="reply">
                  <CommentView c={r} />
                </div>
              ))}
          </div>
        ),
      )}
      <textarea rows={3} placeholder="Comment on the whole PR…" value={body} onChange={(e) => setBody(e.target.value)} />
      <div className="row-end">
        <button className="primary" disabled={!body.trim() || add.isPending} onClick={() => add.mutate()}>
          Comment
        </button>
      </div>
    </div>
  );
}

function reviewVerb(state: string) {
  return { APPROVED: "approved", CHANGES_REQUESTED: "requested changes", COMMENTED: "reviewed", DISMISSED: "review dismissed" }[state] ?? state.toLowerCase();
}

function BatchBar() {
  const ctx = useCommentCtx();
  const { apply } = useCommentActions();
  if (!ctx || ctx.batch.size === 0) return null;
  return (
    <div className="batch-bar">
      {ctx.batch.size} suggestion{ctx.batch.size > 1 ? "s" : ""} selected
      <button className="primary small" disabled={apply.isPending} onClick={() => apply.mutate([...ctx.batch.values()])}>
        Commit as one change
      </button>
      <button className="link" onClick={ctx.clearBatch}>
        Clear
      </button>
      {apply.error && <span className="warn small">{apply.error.message}</span>}
    </div>
  );
}
