import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate } from "@tanstack/react-router";
import { useEffect, useState } from "react";
import { api, type InboxItem, type PR } from "../lib/api";
import { LabelChip } from "../components/MetaPanel";
import { ago } from "../lib/util";

export function HomePage() {
  const [state, setState] = useState("inbox");
  const inbox = useQuery({ queryKey: ["prs", "inbox"], queryFn: api.inbox, enabled: state === "inbox" });
  const prs = useQuery({ queryKey: ["prs", "list", state], queryFn: () => api.prs(state), enabled: state !== "inbox" });
  const repos = useQuery({ queryKey: ["repos"], queryFn: api.repos });
  const me = useQuery({ queryKey: ["me"], queryFn: api.me, staleTime: Infinity });
  const ib = inbox.data;
  const total = ib ? ib.reviewRequested.length + ib.mine.length + ib.updatedSinceReview.length + ib.assigned.length + ib.recent.length : 0;

  return (
    <div className="home">
      <div className="home-main">
        <div className="row">
          <h1>{state === "inbox" ? "Inbox" : "Pull requests"}</h1>
          <span className="spacer" />
          <select value={state} onChange={(e) => setState(e.target.value)}>
            <option value="inbox">Inbox</option>
            <option value="open">All open</option>
            <option value="closed">Closed</option>
            <option value="merged">Merged</option>
            <option value="all">All</option>
          </select>
          <Link to="/new" className="button primary">
            New PR
          </Link>
        </div>
        {state === "inbox" && ib && (
          <>
            {total === 0 && (
              <div className="empty">{repos.data?.length ? "Nothing open. Push a branch and open a PR here." : "Add a repository to get started."}</div>
            )}
            <Group title="Needs your review" items={ib.reviewRequested} accent />
            <Group title="Updated since your review" items={ib.updatedSinceReview} />
            <Group title="Your pull requests" items={ib.mine} />
            <Group title="Assigned to you" items={ib.assigned} />
            <Group title="Other open pull requests" items={ib.recent} />
          </>
        )}
        {state !== "inbox" && (
          <>
            {prs.data?.length === 0 && <div className="empty">No pull requests.</div>}
            <ul className="pr-list">{prs.data?.map((p) => <PRRow key={p.id} p={p} />)}</ul>
          </>
        )}
      </div>
      <aside className="home-side">
        <Repos github={!!me.data?.github} />
        <div className="status small muted">
          <div>Signed in as @{me.data?.user}</div>
          <div>GitHub: {me.data?.github ? "connected" : "not connected (local only)"}</div>
          <div>Media storage: {me.data?.storage ? "connected" : "not configured"}</div>
        </div>
      </aside>
    </div>
  );
}

function Group({ title, items, accent }: { title: string; items: InboxItem[]; accent?: boolean }) {
  if (!items.length) return null;
  return (
    <section className={`inbox-group ${accent ? "accent" : ""}`}>
      <h2>
        {title} <span className="muted">{items.length}</span>
      </h2>
      <ul className="pr-list">
        {items.map((p) => (
          <PRRow key={p.id} p={p} item={p} />
        ))}
      </ul>
    </section>
  );
}

function PRRow({ p, item }: { p: PR; item?: InboxItem }) {
  return (
    <li>
      <Link to="/prs/$id" params={{ id: String(p.id) }}>
        <span className={`state-dot state-${p.draft && p.state === "open" ? "draft" : p.state}`} />
        <div className="pr-row-main">
          <div className="row">
            <span className="pr-list-title">{p.title}</span>
            {p.meta?.labels.map((l) => (
              <LabelChip key={l.name} l={l} />
            ))}
          </div>
          <span className="muted small">
            {p.repo}
            {p.githubNumber > 0 && ` #${p.githubNumber}`} · @{p.author} · {ago(p.updatedAt)}
            {item?.reason && <> · <span className={`reason waiting-${item.waitingOn ?? ""}`}>{item.reason}</span></>}
          </span>
        </div>
        <span className="spacer" />
        {item && item.approvals > 0 && <span className="pill good">✓ {item.approvals}</span>}
        {item && item.changesRequested > 0 && <span className="pill bad">✕ {item.changesRequested}</span>}
        {item && item.openThreads > 0 && <span className="muted small">💬 {item.openThreads} open</span>}
        {!!p.stats?.media && <span className="tag">▶ {p.stats.media}</span>}
      </Link>
    </li>
  );
}

function Repos({ github }: { github: boolean }) {
  const qc = useQueryClient();
  const repos = useQuery({ queryKey: ["repos"], queryFn: api.repos });
  const [source, setSource] = useState("");
  const add = useMutation({
    mutationFn: () => api.addRepo(source),
    onSuccess: () => {
      setSource("");
      qc.invalidateQueries({ queryKey: ["repos"] });
    },
  });
  const imp = useMutation({
    mutationFn: (name: string) => api.importRepo(name),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["prs"] }),
  });
  const fetchRepo = useMutation({
    mutationFn: (name: string) => api.fetchRepo(name),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["repos"] }),
  });
  return (
    <div className="repos">
      <strong>Repositories</strong>
      <ul>
        {repos.data?.map((r) => (
          <li key={r.id}>
            <div>
              {r.name}
              {r.githubOwner && <span className="muted small"> · {r.githubOwner}/{r.githubRepo}</span>}
            </div>
            <div className="row small">
              <span className="muted">fetched {r.lastFetched ? ago(r.lastFetched) : "never"}</span>
              <button className="link" onClick={() => fetchRepo.mutate(r.name)} disabled={fetchRepo.isPending}>
                Fetch
              </button>
              {github && r.githubOwner && (
                <button className="link" onClick={() => imp.mutate(r.name)} disabled={imp.isPending} title="Import PRs opened on github.com">
                  Import PRs
                </button>
              )}
            </div>
          </li>
        ))}
      </ul>
      {imp.data && <p className="small muted">Imported {imp.data.imported} of {imp.data.open} open PRs.</p>}
      {imp.error && <p className="warn small">{imp.error.message}</p>}
      <form
        onSubmit={(e) => {
          e.preventDefault();
          if (source.trim()) add.mutate();
        }}
      >
        <input value={source} placeholder="owner/repo, GitHub URL or local path" onChange={(e) => setSource(e.target.value)} />
        <button disabled={add.isPending}>{add.isPending ? "Cloning…" : "Add"}</button>
      </form>
      {add.error && <p className="warn small">{add.error.message}</p>}
    </div>
  );
}

export function NewPRPage() {
  const navigate = useNavigate();
  const repos = useQuery({ queryKey: ["repos"], queryFn: api.repos });
  const me = useQuery({ queryKey: ["me"], queryFn: api.me, staleTime: Infinity });
  const [repo, setRepo] = useState("");
  const [base, setBase] = useState("main");
  const [head, setHead] = useState("");
  const [title, setTitle] = useState("");
  const [body, setBody] = useState("");
  const [publish, setPublish] = useState(true);
  const [draft, setDraft] = useState(false);
  const [reviewers, setReviewers] = useState("");

  useEffect(() => {
    if (!repo && repos.data?.[0]) setRepo(repos.data[0].name);
  }, [repos.data, repo]);
  const branches = useQuery({ queryKey: ["branches", repo], queryFn: () => api.branches(repo), enabled: !!repo });
  useEffect(() => {
    const b = branches.data;
    if (!b) return;
    if (!b.includes(base)) setBase(b.includes("main") ? "main" : b.includes("master") ? "master" : b[0] ?? "");
    if (!head) setHead(b.find((x) => x !== "main" && x !== "master") ?? "");
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [branches.data]);
  useEffect(() => {
    if (head && !title) setTitle(head.replace(/^[^/]+\//, "").replace(/[-_]/g, " ").replace(/^./, (c) => c.toUpperCase()));
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [head]);

  const repoInfo = repos.data?.find((r) => r.name === repo);
  const canPublish = !!me.data?.github && !!repoInfo?.githubOwner;
  const create = useMutation({
    mutationFn: () =>
      api.createPR({
        repo,
        title,
        body,
        baseRef: base,
        headRef: head,
        publish: publish && canPublish,
        draft,
        reviewers: reviewers.split(/[\s,]+/).map((r) => r.replace(/^@/, "")).filter(Boolean),
      }),
    onSuccess: (p) => navigate({ to: "/prs/$id", params: { id: String(p.id) } }),
  });

  return (
    <div className="new-pr">
      <Link to="/" className="muted">
        ← PRs
      </Link>
      <h1>Open a pull request</h1>
      <p className="muted">Push your branch to GitHub first. Unbottle opens the GitHub PR for you; add a walkthrough, video and diagrams once it's created.</p>
      <div className="form-grid">
        <label>Repository</label>
        <select value={repo} onChange={(e) => (setRepo(e.target.value), setHead(""))}>
          {repos.data?.map((r) => (
            <option key={r.id}>{r.name}</option>
          ))}
        </select>
        <label>Merge</label>
        <div className="row">
          <select value={head} onChange={(e) => setHead(e.target.value)}>
            <option value="">Choose branch…</option>
            {branches.data?.map((b) => (
              <option key={b}>{b}</option>
            ))}
          </select>
          <span>into</span>
          <select value={base} onChange={(e) => setBase(e.target.value)}>
            {branches.data?.map((b) => (
              <option key={b}>{b}</option>
            ))}
          </select>
        </div>
        <label>Title</label>
        <input value={title} onChange={(e) => setTitle(e.target.value)} />
        <label>Description</label>
        <textarea rows={8} value={body} placeholder="Why this change? What should reviewers focus on? (Markdown)" onChange={(e) => setBody(e.target.value)} />
        <label>Reviewers</label>
        <input value={reviewers} placeholder="@alice, @bob, org/team" disabled={!publish || !canPublish} onChange={(e) => setReviewers(e.target.value)} />
        <label />
        <div className="row">
          <label className="check" title={canPublish ? "" : "Repo not linked to GitHub or no token"}>
            <input type="checkbox" checked={publish && canPublish} disabled={!canPublish} onChange={(e) => setPublish(e.target.checked)} /> Open on GitHub
          </label>
          <label className="check">
            <input type="checkbox" checked={draft} disabled={!publish || !canPublish} onChange={(e) => setDraft(e.target.checked)} /> Draft
          </label>
          <span className="spacer" />
          <button className="primary" disabled={!repo || !head || !title.trim() || head === base || create.isPending} onClick={() => create.mutate()}>
            {create.isPending ? "Creating…" : "Create PR"}
          </button>
        </div>
      </div>
      {create.error && <p className="warn">{create.error.message}</p>}
    </div>
  );
}
