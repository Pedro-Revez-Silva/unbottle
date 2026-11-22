import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate, useSearch } from "@tanstack/react-router";
import { useEffect, useState } from "react";
import { api, displayName, type InboxItem, type Me, type PR } from "../lib/api";
import { AppBar } from "../components/AppBar";
import { LabelChip } from "../components/MetaPanel";
import { GitHubNotice } from "../components/SyncStatus";
import { GitHubRepoPicker } from "../components/GitHubRepoPicker";
import { VisibilityBadge } from "./Publications";
import { ago } from "../lib/util";

export function HomePage() {
  const [state, setState] = useState("inbox");
  // The GitHub repository picker, opened from the Repositories panel or the empty inbox.
  const [picking, setPicking] = useState(false);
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
              {total === 0 && <EmptyInbox hasRepos={!!repos.data?.length} me={me.data} onPick={() => setPicking(true)} />}
              <Group title="Needs your review" items={ib.reviewRequested} accent />
              <Group title="Updated since your review" items={ib.updatedSinceReview} />
              <Group title="Your pull requests" items={ib.mine} />
              <Group title="Assigned to you" items={ib.assigned} />
              <Group title="Other open pull requests" items={ib.recent} />
            </>
          )}
          {state !== "inbox" && prs.data && (
            <>
              {prs.data.length === 0 && (
                <div className="empty-card">
                  <strong>No {state === "all" ? "" : `${state} `}pull requests</strong>
                  {state === "open" && (
                    <Link to="/new" className="button">
                      Open a pull request
                    </Link>
                  )}
                </div>
              )}
              {prs.data.length > 0 && <ul className="pr-list">{prs.data.map((p) => <PRRow key={p.id} p={p} />)}</ul>}
            </>
          )}
        </main>
        <aside className="home-side">
          <Repos github={!!me.data?.github} picking={picking} setPicking={setPicking} />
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

// Matches the server's repository name rule (repoName in the API).
const repoNameOK = /^[A-Za-z0-9._-]+$/;
const repoNameRule = "Use letters, numbers, dots, hyphens or underscores, without spaces.";

// Server refusals are lower-case phrases; show them as sentences.
function sentence(msg: string) {
  return msg ? msg[0].toUpperCase() + msg.slice(1) : msg;
}

function focusHostedName() {
  const input = document.getElementById("hosted-name");
  input?.scrollIntoView({ block: "center" });
  input?.focus();
}

// The GitHub link redirect; the server sends the person back here afterwards.
function useLinkGitHub() {
  return useMutation({
    mutationFn: () => api.linkGitHub(location.pathname + location.search),
    onSuccess: (r) => (location.href = r.url),
  });
}

// What an empty inbox can offer depends on how this person can get a repository: from
// GitHub (linked, or linking possible), by an administrator's grant, or by creating one.
function EmptyInbox({ hasRepos, me, onPick }: { hasRepos: boolean; me?: Me; onPick: () => void }) {
  const link = useLinkGitHub();
  if (hasRepos)
    return (
      <div className="empty-card">
        <strong>You're all caught up</strong>
        <span>Nothing is waiting on you. Open a pull request from a branch, or import PRs opened on GitHub.</span>
        <Link to="/new" className="button">
          Open a pull request
        </Link>
      </div>
    );
  if (me?.mode === "workos" && !me.githubLink.linked)
    return (
      <div className="empty-card">
        <strong>No repositories available yet</strong>
        <span>
          {me.githubLink.canLink
            ? "Link your GitHub account to add GitHub repositories you can access. Repositories shared in Unbottle appear once an administrator grants you access, and you can create one hosted by Unbottle."
            : "Repositories appear here once an administrator grants you access. You can also create a repository hosted by Unbottle; no GitHub account is needed."}
        </span>
        <div className="row empty-actions">
          {me.githubLink.canLink && (
            <button className="primary" disabled={link.isPending} onClick={() => link.mutate()}>
              {link.isPending ? "Opening GitHub…" : "Link GitHub to add repositories"}
            </button>
          )}
          <button onClick={focusHostedName}>Create a hosted repository</button>
        </div>
        {link.error && (
          <span className="field-error" role="alert">
            {sentence(link.error.message)}
          </span>
        )}
      </div>
    );
  const pickable = !!me?.github && me.mode !== "dev";
  return (
    <div className="empty-card">
      <strong>Add a repository to get started</strong>
      <span>
        {pickable
          ? "Choose one of your GitHub repositories for this workspace, or create one hosted by Unbottle."
          : me?.mode === "dev"
            ? "Use the Repositories panel with an owner/repo name, a GitHub URL or a local path."
            : "Use the Repositories panel with an owner/repo name or GitHub URL, or create one hosted by Unbottle."}
      </span>
      <div className="row empty-actions">
        {pickable && (
          <button className="primary" onClick={onPick}>
            Choose GitHub repositories
          </button>
        )}
        <button onClick={focusHostedName}>Create a hosted repository</button>
      </div>
    </div>
  );
}

function Repos({ github, picking, setPicking }: { github: boolean; picking: boolean; setPicking: (v: boolean) => void }) {
  const qc = useQueryClient();
  const repos = useQuery({ queryKey: ["repos"], queryFn: api.repos });
  const me = useQuery({ queryKey: ["me"], queryFn: api.me, staleTime: Infinity });
  const m = me.data;
  const link = useLinkGitHub();
  const [source, setSource] = useState("");
  const add = useMutation({
    mutationFn: () => api.addRepo(source.trim()),
    onSuccess: () => {
      setSource("");
      qc.invalidateQueries({ queryKey: ["repos"] });
    },
  });
  const navigate = useNavigate();
  const [hosted, setHosted] = useState("");
  const hostedName = hosted.trim();
  const hostedInvalid = !!hostedName && !repoNameOK.test(hostedName);
  const createHosted = useMutation({
    mutationFn: () => api.createHostedRepo(hostedName),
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
  // WorkOS members add GitHub repositories with their linked GitHub account; without one
  // the server refuses, so offer linking (or say it isn't possible) instead of the form.
  const workos = m?.mode === "workos";
  const ghUsable = !workos || !!m?.githubLink.linked;
  const pickable = !!m?.github && m.mode !== "dev";
  const installUrl = m?.githubLink.installUrl || undefined;
  const hostedError = hostedInvalid ? repoNameRule : createHosted.error ? sentence(createHosted.error.message) : "";
  return (
    <section className="card repos" aria-labelledby="repos-title">
      <h2 className="card-title" id="repos-title">
        Repositories
      </h2>
      {repos.isPending && <span className="spinner" aria-label="Loading repositories" />}
      {repos.error && (
        <p className="field-error" role="alert">
          Couldn't load repositories: {repos.error.message}{" "}
          <button className="link small" onClick={() => repos.refetch()}>
            Try again
          </button>
        </p>
      )}
      {!!repos.data?.length && (
        <ul>
          {repos.data.map((r) => (
            <li key={r.id}>
              <div className="repo-name">
                <Link to="/repos/$name" params={{ name: r.name }} className="repo-link" title="Browse code, history and branches">
                  <strong>{r.name}</strong>
                </Link>
                {r.githubOwner && <span className="muted small"> · {r.githubOwner}/{r.githubRepo}</span>}
                {r.view !== "published" && r.native && <span className="tag" title="Hosted by Unbottle; access granted here">hosted</span>}
                {r.view !== "published" && !r.native && r.authority === "local" && <span className="tag" title="Access granted in Unbottle, not by GitHub permissions">Unbottle access</span>}
                {r.view !== "published" && r.transport === "bot" && <span className="tag" title="Copies on GitHub are sent by the Unbottle bot">via bot</span>}
                <VisibilityBadge visibility={r.visibilityInEffect ?? r.visibility} published={r.view === "published"} />
              </div>
              {r.view === "published" ? (
                <div className="row small">
                  <span className="muted">Published branches only</span>
                </div>
              ) : (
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
              )}
            </li>
          ))}
        </ul>
      )}
      {repos.data?.length === 0 && <p className="small muted">No repositories in this workspace yet.</p>}
      {fetchRepo.error && (
        <p className="field-error" role="alert">
          Couldn't fetch {fetchRepo.variables}: {sentence(fetchRepo.error.message)}
        </p>
      )}
      {imp.data && <p className="small muted" role="status">Imported {imp.data.imported} of {imp.data.open} open PRs.</p>}
      {imp.error && (
        <p className="field-error" role="alert">
          Couldn't import PRs: {sentence(imp.error.message)}
        </p>
      )}

      <div className="repo-forms">
        {ghUsable ? (
          <div className="repo-form">
            <span className="repo-form-label">{m?.mode === "dev" ? "Add a repository" : "Add from GitHub"}</span>
            {pickable &&
              (picking ? (
                <GitHubRepoPicker installUrl={installUrl} onClose={() => setPicking(false)} />
              ) : (
                <button className="small" onClick={() => setPicking(true)}>
                  Choose from your GitHub repositories…
                </button>
              ))}
            <form
              className="repo-form-row"
              onSubmit={(e) => {
                e.preventDefault();
                if (source.trim()) add.mutate();
              }}
            >
              <input
                id="repo-source"
                value={source}
                aria-label="Repository to add"
                aria-invalid={!!add.error || undefined}
                aria-describedby={add.error ? "repo-source-error" : undefined}
                placeholder={m?.mode === "dev" ? "owner/repo, URL or path" : "owner/repo or GitHub URL"}
                onChange={(e) => {
                  setSource(e.target.value);
                  add.reset();
                }}
              />
              <button disabled={add.isPending || !source.trim()}>{add.isPending ? "Cloning…" : "Add"}</button>
            </form>
            {add.error && (
              <p className="field-error" id="repo-source-error" role="alert">
                {sentence(add.error.message)}
              </p>
            )}
          </div>
        ) : (
          <div className="repo-form">
            <span className="repo-form-label">GitHub repositories</span>
            {m?.githubLink.canLink ? (
              <>
                <span className="muted small">Link your GitHub account to add repositories you can access on GitHub.</span>
                <button className="small" disabled={link.isPending} onClick={() => link.mutate()}>
                  {link.isPending ? "Opening GitHub…" : "Link GitHub to add repositories"}
                </button>
                {link.error && (
                  <p className="field-error" role="alert">
                    {sentence(link.error.message)}
                  </p>
                )}
              </>
            ) : (
              <span className="muted small">GitHub repositories aren't available on this server. Ask an administrator for access, or create a hosted repository.</span>
            )}
          </div>
        )}
        <form
          className="repo-form"
          onSubmit={(e) => {
            e.preventDefault();
            if (hostedName && !hostedInvalid) createHosted.mutate();
          }}
        >
          <label htmlFor="hosted-name" className="repo-form-label">
            New hosted repository name
          </label>
          <div className="repo-form-row">
            <input
              id="hosted-name"
              value={hosted}
              placeholder="e.g. team-notes"
              aria-invalid={!!hostedError || undefined}
              aria-describedby={hostedError ? "hosted-name-error" : "hosted-name-hint"}
              onChange={(e) => {
                setHosted(e.target.value);
                createHosted.reset();
              }}
            />
            <button disabled={createHosted.isPending || !hostedName || hostedInvalid}>{createHosted.isPending ? "Creating…" : "Create"}</button>
          </div>
          {hostedError ? (
            <p className="field-error" id="hosted-name-error" role="alert">
              {hostedError}
            </p>
          ) : (
            <p className="muted small field-hint" id="hosted-name-hint">
              Hosted by Unbottle; no GitHub account needed. You choose who has access.
            </p>
          )}
        </form>
      </div>
    </section>
  );
}

export function NewPRPage() {
  const navigate = useNavigate();
  const repos = useQuery({ queryKey: ["repos"], queryFn: api.repos });
  const me = useQuery({ queryKey: ["me"], queryFn: api.me, staleTime: Infinity });
  const wanted = useSearch({ strict: false }) as { repo?: string };
  const [repo, setRepo] = useState(wanted.repo ?? "");
  const [base, setBase] = useState("main");
  const [head, setHead] = useState("");
  const [title, setTitle] = useState("");
  const [body, setBody] = useState("");
  const [publish, setPublish] = useState(true);
  const [draft, setDraft] = useState(false);
  const [reviewers, setReviewers] = useState("");

  useEffect(() => {
    if (repos.data?.[0] && !repos.data.some((r) => r.name === repo)) setRepo(repos.data[0].name);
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

  const otherBranches = branches.data?.filter((b) => b !== base) ?? [];

  if (repos.isPending || repos.error || repos.data.length === 0)
    return (
      <>
        <AppBar />
        <main className="new-pr">
          <h1>Open a pull request</h1>
          {repos.isPending && <span className="spinner" aria-label="Loading repositories" />}
          {repos.error && (
            <div className="empty-card" role="alert">
              <strong>Couldn't load repositories</strong>
              <span>{repos.error.message}</span>
              <button onClick={() => repos.refetch()}>Try again</button>
            </div>
          )}
          {repos.data?.length === 0 && (
            <div className="empty-card">
              <strong>No repository to open it in yet</strong>
              <span>Add a GitHub repository or create one hosted by Unbottle in the Repositories panel on the Inbox, then come back here.</span>
              <Link to="/" className="button primary">
                Go to Repositories
              </Link>
            </div>
          )}
        </main>
      </>
    );

  return (
    <>
    <AppBar />
    <main className="new-pr">
      <h1>Open a pull request</h1>
      <p className="muted">
        {repoInfo?.native
          ? "Import your branch on the repository's Access page first (a git bundle, or unbottle repo push), or push it with Git to the clone URL on the repository's page. "
          : repoInfo?.githubOwner
            ? `Push your branch to GitHub first.${canPublish ? " Unbottle can open the GitHub PR for you." : ""} `
            : "Push your branch first. "}
        Add a walkthrough, video and diagrams once it's created.
      </p>      <div className="form-grid">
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
        {(branches.error || (branches.data && otherBranches.length === 0)) && (
          <>
            <span />
            <p className={branches.error ? "field-error" : "muted small field-hint"} role={branches.error ? "alert" : undefined}>
              {branches.error ? (
                <>Couldn't list branches: {branches.error.message}</>
              ) : repoInfo?.native ? (
                <>
                  {repo} has no branch to merge yet.{" "}
                  <Link to="/repos/$name" params={{ name: repo }}>
                    Push one with Git
                  </Link>{" "}
                  or{" "}
                  <Link to="/repos/$name/access" params={{ name: repo }}>
                    import branches
                  </Link>
                </>
              ) : (
                <>{repo} has no branch to merge yet. Push one, then use Fetch in the Repositories panel.</>
              )}
            </p>
          </>
        )}
        <label htmlFor="pr-title">Title</label>
        <input id="pr-title" value={title} onChange={(e) => setTitle(e.target.value)} />
        <label htmlFor="pr-description">Description</label>
        <textarea id="pr-description" rows={8} value={body} placeholder="Why this change? What should reviewers focus on? (Markdown)" onChange={(e) => setBody(e.target.value)} />
        <label htmlFor="pr-reviewers">Reviewers</label>
        <input id="pr-reviewers" value={reviewers} placeholder="@alice, @bob, org/team" disabled={!publish || !canPublish} onChange={(e) => setReviewers(e.target.value)} />
        <label />
        <div className="row">
          <label className="check" title={canPublish ? "" : repoInfo?.native ? "Hosted by Unbottle: there's no GitHub copy" : "Needs a linked GitHub account or the Unbottle bot"}>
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
