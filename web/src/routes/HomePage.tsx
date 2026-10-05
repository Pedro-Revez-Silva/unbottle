import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate } from "@tanstack/react-router";
import { useEffect, useState } from "react";
import { api } from "../lib/api";
import { ago } from "../lib/util";

export function HomePage() {
  const [state, setState] = useState("open");
  const prs = useQuery({ queryKey: ["prs", state], queryFn: () => api.prs(state) });
  const repos = useQuery({ queryKey: ["repos"], queryFn: api.repos });
  const me = useQuery({ queryKey: ["me"], queryFn: api.me, staleTime: Infinity });

  return (
    <div className="home">
      <div className="home-main">
        <div className="row">
          <h1>Pull requests</h1>
          <span className="spacer" />
          <select value={state} onChange={(e) => setState(e.target.value)}>
            <option value="open">Open</option>
            <option value="closed">Closed</option>
            <option value="merged">Merged</option>
            <option value="all">All</option>
          </select>
          <Link to="/new" className="button primary">
            New PR
          </Link>
        </div>
        {prs.data?.length === 0 && (
          <div className="empty">
            {repos.data?.length ? "No pull requests yet. Push a branch and open one here." : "Add a repository to get started."}
          </div>
        )}
        <ul className="pr-list">
          {prs.data?.map((p) => (
            <li key={p.id}>
              <Link to="/prs/$id" params={{ id: String(p.id) }}>
                <span className={`state-dot state-${p.state}`} />
                <span className="pr-list-title">{p.title}</span>
                <span className="muted small">
                  {p.repo} · @{p.author} · {ago(p.updatedAt)}
                  {p.githubNumber > 0 && ` · #${p.githubNumber}`}
                </span>
                <span className="spacer" />
                {!!p.stats?.media && <span className="tag">▶ {p.stats.media}</span>}
                {!!p.stats?.comments && <span className="muted small">💬 {p.stats.comments}</span>}
              </Link>
            </li>
          ))}
        </ul>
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
      <p className="muted">Push your branch to GitHub first. Lens opens the GitHub PR for you; add a walkthrough, video and diagrams once it's created.</p>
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
