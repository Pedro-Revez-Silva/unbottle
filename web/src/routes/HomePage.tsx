import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate } from "@tanstack/react-router";
import { useEffect, useState } from "react";
import { api, displayName, type InboxItem, type PR } from "../lib/api";
import { AppBar } from "../components/AppBar";
import { LabelChip } from "../components/MetaPanel";
import { GitHubNotice } from "../components/SyncStatus";
import { ago } from "../lib/util";

export function HomePage() {
  const [state, setState] = useState("inbox");
  const inbox = useQuery({ queryKey: ["prs", "inbox"], queryFn: api.inbox, enabled: state === "inbox" });
  const prs = useQuery({ queryKey: ["prs", "list", state], queryFn: () => api.prs(state), enabled: state !== "inbox" });
  const repos = useQuery({ queryKey: ["repos"], queryFn: api.repos });
  const me = useQuery({ queryKey: ["me"], queryFn: api.me, staleTime: Infinity });
  const ib = inbox.data;
  const total = ib ? ib.reviewRequested.length + ib.mine.length + ib.updatedSinceReview.length + ib.assigned.length + ib.recent.length : 0;
  const list = state === "inbox" ? inbox : prs;

  return (
    <>
      <AppBar />
      <div className="home">
        <main className="home-main">
          <div className="home-head">
            <h1>{state === "inbox" ? "Inbox" : "Pull requests"}</h1>
            <select value={state} aria-label="Show" onChange={(e) => setState(e.target.value)}>
              <option value="inbox">Inbox</option>
              <option value="open">All open</option>
              <option value="closed">Closed</option>
              <option value="merged">Merged</option>
              <option value="all">All</option>
            </select>
          </div>
          <GitHubNotice refreshOn={list.dataUpdatedAt || undefined} />
          {list.isPending && <ListSkeleton />}
          {list.error && (
            <div className="empty-card" role="alert">
              <strong>Couldn't load pull requests</strong>
              <span>{list.error.message}</span>
              <button onClick={() => list.refetch()}>Try again</button>
            </div>
          )}
          {state === "inbox" && ib && (
            <>
              {total === 0 &&
                (repos.data?.length ? (
                  <div className="empty-card">
                    <strong>You're all caught up</strong>
                    <span>Nothing is waiting on you. Open a pull request from a pushed branch, or import PRs opened on GitHub.</span>
                    <Link to="/new" className="button">
                      Open a pull request
                    </Link>
                  </div>
                ) : me.data?.mode === "workos" && !me.data.githubLink.linked ? (
                  <div className="empty-card">
                    <strong>No repositories available yet</strong>
                    <span>
                      GitHub repositories are shown according to your own GitHub permissions; use the link at the top of the page. Repositories whose
                      administrators grant access in Unbottle appear once you're given access, and you can create one hosted by Unbottle in the
                      Repositories panel.
                    </span>
                  </div>
                ) : (
                  <div className="empty-card">
                    <strong>Add a repository to get started</strong>
                    <span>Use the Repositories panel with an owner/repo name or GitHub URL.</span>
                  </div>
                ))}
              <Group title="Needs your review" items={ib.reviewRequested} accent />
              <Group title="Updated since your review" items={ib.updatedSinceReview} />
              <Group title="Your pull requests" items={ib.mine} />
              <Group title="Assigned to you" items={ib.assigned} />
              <Group title="Other open pull requests" items={ib.recent} />
            </>
          )}
          {state !== "inbox" && prs.data && (
            <>
              {prs.data.length === 0 && <div className="empty-card">No pull requests here.</div>}
              {prs.data.length > 0 && <ul className="pr-list">{prs.data.map((p) => <PRRow key={p.id} p={p} />)}</ul>}
            </>
          )}
        </main>
        <aside className="home-side">
          <Repos github={!!me.data?.github} />
          <div className="card home-status small muted">
            <div>Signed in as {me.data ? displayName(me.data) : ""}</div>
            {me.data?.mode === "workos" && <div>Workspace: {me.data.tenant.name || me.data.tenant.slug}</div>}
            <div>
              GitHub:{" "}
              {me.data?.github ? (
                <span className="ok">connected</span>
              ) : me.data?.mode === "workos" ? (
                "account not linked"
              ) : (
                "not connected (local only)"
              )}
            </div>
            <div>Media storage: {me.data?.storage ? <span className="ok">connected</span> : "not configured"}</div>
          </div>
        </aside>
      </div>
    </>
  );
}

function ListSkeleton() {
  return (
    <ul className="pr-list" aria-busy="true" aria-label="Loading pull requests">
      {[0, 1, 2].map((i) => (
        <li key={i} className="skeleton-row">
          <span className="skeleton" />
          <span className="skeleton" />
        </li>
      ))}
    </ul>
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
        <span className={`state-dot state-${p.draft && p.state === "open" ? "draft" : p.state}`} aria-hidden />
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
        <span className="pr-row-side">
          {p.draft && p.state === "open" && <span className="tag">Draft</span>}
          {item && item.approvals > 0 && <span className="pill good" title={`${item.approvals} approval${item.approvals > 1 ? "s" : ""}`}>✓ {item.approvals}</span>}
          {item && item.changesRequested > 0 && <span className="pill bad" title="Changes requested">✕ {item.changesRequested}</span>}
          {item && item.openThreads > 0 && <span className="muted small">💬 {item.openThreads} open</span>}
          {!!p.stats?.media && <span className="tag" title="Videos, images and diagrams">▶ {p.stats.media}</span>}
        </span>
      </Link>
    </li>
  );
}

function Repos({ github }: { github: boolean }) {
  const qc = useQueryClient();
  const repos = useQuery({ queryKey: ["repos"], queryFn: api.repos });
  const me = useQuery({ queryKey: ["me"], queryFn: api.me, staleTime: Infinity });
  const [source, setSource] = useState("");
  const add = useMutation({
    mutationFn: () => api.addRepo(source),
    onSuccess: () => {
      setSource("");
      qc.invalidateQueries({ queryKey: ["repos"] });
    },
  });
  const navigate = useNavigate();
  const [hosted, setHosted] = useState("");
  const createHosted = useMutation({
    mutationFn: () => api.createHostedRepo(hosted.trim()),
    onSuccess: (r) => {
      setHosted("");
      qc.invalidateQueries({ queryKey: ["repos"] });
      navigate({ to: "/repos/$name/access", params: { name: r.name } });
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
    <div className="card repos">
      <strong className="card-title">Repositories</strong>
      <ul>
        {repos.data?.map((r) => (
          <li key={r.id}>
            <div>
              {r.name}
              {r.githubOwner && <span className="muted small"> · {r.githubOwner}/{r.githubRepo}</span>}
              {r.native && <span className="tag" title="Hosted by Unbottle; access granted here">hosted</span>}
              {!r.native && r.authority === "local" && <span className="tag" title="Access granted in Unbottle, not by GitHub permissions">Unbottle access</span>}
              {r.transport === "bot" && <span className="tag" title="Copies on GitHub are sent by the Unbottle bot">via bot</span>}
            </div>
            <div className="row small">
              <span className="muted">fetched {r.lastFetched ? ago(r.lastFetched) : "never"}</span>
              <button className="link" onClick={() => fetchRepo.mutate(r.name)} disabled={fetchRepo.isPending} title="Fetch the latest branches">
                {fetchRepo.isPending && fetchRepo.variables === r.name ? "Fetching…" : "Fetch"}
              </button>
              {github && r.githubOwner && (
                <button className="link" onClick={() => imp.mutate(r.name)} disabled={imp.isPending} title="Import PRs opened on github.com">
                  {imp.isPending && imp.variables === r.name ? "Importing…" : "Import PRs"}
                </button>
              )}
              <Link className="link" to="/repos/$name/access" params={{ name: r.name }} title="Who can access it, and how copies reach GitHub">
                Access
              </Link>
            </div>
          </li>
        ))}
      </ul>
      {fetchRepo.error && <p className="warn small">{fetchRepo.error.message}</p>}
      {repos.data?.length === 0 && <p className="small muted">No repositories yet.</p>}
      {imp.data && <p className="small muted" role="status">Imported {imp.data.imported} of {imp.data.open} open PRs.</p>}
      {imp.error && <p className="warn small">{imp.error.message}</p>}
      <form
        onSubmit={(e) => {
          e.preventDefault();
          if (source.trim()) add.mutate();
        }}
      >
        <input value={source} aria-label="Repository to add" placeholder={me.data?.mode === "dev" ? "owner/repo, GitHub URL or local path" : "owner/repo or GitHub URL"} onChange={(e) => setSource(e.target.value)} />
        <button disabled={add.isPending || !source.trim()}>{add.isPending ? "Cloning…" : "Add"}</button>
      </form>
      {add.error && <p className="warn small">{add.error.message}</p>}
      <form
        onSubmit={(e) => {
          e.preventDefault();
          if (hosted.trim()) createHosted.mutate();
        }}
      >
        <input value={hosted} aria-label="New hosted repository name" placeholder="New repository hosted by Unbottle" onChange={(e) => setHosted(e.target.value)} />
        <button disabled={createHosted.isPending || !hosted.trim()}>{createHosted.isPending ? "Creating…" : "Create"}</button>
      </form>
      {createHosted.error && <p className="warn small">{createHosted.error.message}</p>}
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
  // Through the bot, members without a linked GitHub account can open the GitHub copy too.
  const canPublish = (!!me.data?.github || repoInfo?.transport === "bot") && !!repoInfo?.githubOwner;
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
    <>
    <AppBar />
    <main className="new-pr">
      <h1>Open a pull request</h1>
      <p className="muted">Push your branch to GitHub first. Unbottle opens the GitHub PR for you; add a walkthrough, video and diagrams once it's created.</p>
      <div className="form-grid">
        <label htmlFor="pr-repo">Repository</label>
        <select id="pr-repo" value={repo} onChange={(e) => (setRepo(e.target.value), setHead(""))}>
          {repos.data?.map((r) => (
            <option key={r.id}>{r.name}</option>
          ))}
        </select>
        <label htmlFor="pr-head">Merge</label>
        <div className="row">
          <select id="pr-head" value={head} onChange={(e) => setHead(e.target.value)}>
            <option value="">Choose branch…</option>
            {branches.data?.map((b) => (
              <option key={b}>{b}</option>
            ))}
          </select>
          <span>into</span>
          <select aria-label="Base branch" value={base} onChange={(e) => setBase(e.target.value)}>
            {branches.data?.map((b) => (
              <option key={b}>{b}</option>
            ))}
          </select>
        </div>
        <label htmlFor="pr-title">Title</label>
        <input id="pr-title" value={title} onChange={(e) => setTitle(e.target.value)} />
        <label htmlFor="pr-description">Description</label>
        <textarea id="pr-description" rows={8} value={body} placeholder="Why this change? What should reviewers focus on? (Markdown)" onChange={(e) => setBody(e.target.value)} />
        <label htmlFor="pr-reviewers">Reviewers</label>
        <input id="pr-reviewers" value={reviewers} placeholder="@alice, @bob, org/team" disabled={!publish || !canPublish} onChange={(e) => setReviewers(e.target.value)} />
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
      {create.error && (
        <p className="warn" role="alert">
          {create.error.message}
        </p>
      )}
    </main>
    </>
  );
}
