import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useNavigate, useSearch } from "@tanstack/react-router";
import { useEffect, useState } from "react";
import { api, displayName, type InboxItem, type Me, type PR } from "../lib/api";
import { AppBar } from "../components/AppBar";
import { Icon, type IconName } from "../components/Icons";
import { LabelChip } from "../components/MetaPanel";
import { GitHubNotice } from "../components/SyncStatus";
import { GitHubRepoPicker } from "../components/GitHubRepoPicker";
import { VisibilityBadge } from "./Publications";
import { ago, useTitle } from "../lib/util";

type View = "inbox" | "open" | "merged" | "closed" | "all";

const VIEWS: { value: View; label: string }[] = [
  { value: "inbox", label: "Inbox" },
  { value: "open", label: "Open" },
  { value: "merged", label: "Merged" },
  { value: "closed", label: "Closed" },
  { value: "all", label: "All" },
];

const plural = (n: number, one: string) => `${n} ${one}${n === 1 ? "" : "s"}`;

export function HomePage() {
  const navigate = useNavigate();
  const search = useSearch({ strict: false }) as { view?: View; repo?: string; q?: string };
  const state = search.view ?? "inbox";
  useTitle(state === "inbox" ? "Inbox · Unbottle" : "Pull requests · Unbottle");
  const repoFilter = search.repo ?? "";
  const query = search.q ?? "";
  const setSearch = (patch: Partial<{ view?: View; repo?: string; q?: string }>) => {
    const next = { view: state, repo: repoFilter || undefined, q: query || undefined, ...patch };
    void navigate({
      to: "/",
      search: {
        ...(next.view && next.view !== "inbox" ? { view: next.view } : {}),
        ...(next.repo ? { repo: next.repo } : {}),
        ...(next.q ? { q: next.q } : {}),
      },
      replace: true,
    });
  };
  const [picking, setPicking] = useState(false);
  const inbox = useQuery({ queryKey: ["prs", "inbox"], queryFn: api.inbox, enabled: state === "inbox" });
  const prs = useQuery({ queryKey: ["prs", "list", state], queryFn: () => api.prs(state), enabled: state !== "inbox" });
  const repos = useQuery({ queryKey: ["repos"], queryFn: api.repos });
  const me = useQuery({ queryKey: ["me"], queryFn: api.me, staleTime: Infinity });
  const ib = inbox.data;
  const qLower = query.trim().toLowerCase();
  const matches = (p: PR) =>
    (!repoFilter || p.repo === repoFilter) &&
    (!qLower || p.title.toLowerCase().includes(qLower) || p.repo.toLowerCase().includes(qLower) || p.author.toLowerCase().includes(qLower) || (p.githubNumber > 0 && `#${p.githubNumber}`.includes(qLower)));
  const filterItems = <T extends PR>(xs: T[]) => (repoFilter || qLower ? xs.filter(matches) : xs);
  const fReview = ib ? filterItems(ib.reviewRequested) : [];
  const fUpdated = ib ? filterItems(ib.updatedSinceReview) : [];
  const fMine = ib ? filterItems(ib.mine) : [];
  const fAssigned = ib ? filterItems(ib.assigned) : [];
  const fRecent = ib ? filterItems(ib.recent) : [];
  const rawTotal = ib ? ib.reviewRequested.length + ib.mine.length + ib.updatedSinceReview.length + ib.assigned.length + ib.recent.length : 0;
  const shownTotal = fReview.length + fUpdated.length + fMine.length + fAssigned.length + fRecent.length;
  const fPRs = prs.data ? filterItems(prs.data) : [];
  const importingRepos = (repos.data ?? []).filter((r) => r.importState === "importing");
  const list = state === "inbox" ? inbox : prs;
  const filtering = !!(repoFilter || qLower);
  const onYou = fReview.length + fMine.filter((p) => p.waitingOn === "me").length;
  const waiting = [onYou && `${onYou} waiting on you`, fUpdated.length && `${fUpdated.length} updated since your review`].filter(Boolean).join(" · ");
  const listed = fPRs.length ? plural(fPRs.length, state === "all" ? "pull request" : `${state} pull request`) : "";
  const summary = state !== "inbox" ? listed : shownTotal > 0 ? waiting || "Nothing is waiting on you." : "";
  const showFilters = (repos.data?.length ?? 0) > 1 || rawTotal > 0 || (prs.data?.length ?? 0) > 0 || filtering;

  return (
    <>
      <AppBar />
      <div className="home">
        <main className="home-main" id="main-content" tabIndex={-1}>
          <div className="home-head">
            <div className="home-title">
              <h1>{state === "inbox" ? "Inbox" : "Pull requests"}</h1>
              <p className="home-load muted" aria-live="polite">
                {summary}
              </p>
            </div>
            <div className="home-filters">
              <div className="pills" role="group" aria-label="Show">
                {VIEWS.map((v) => (
                  <button key={v.value} type="button" className="pill" aria-pressed={state === v.value} onClick={() => setSearch({ view: v.value })}>
                    {v.label}
                  </button>
                ))}
              </div>
              {showFilters && (
                <span className="home-search">
                  <Icon name="search" size={14} />
                  <input type="search" aria-label="Filter pull requests" placeholder="Filter PRs…" value={query} onChange={(e) => setSearch({ q: e.target.value })} />
                </span>
              )}
              {(repos.data?.length ?? 0) > 1 && (
                <span className="select home-repo">
                  <select value={repoFilter} aria-label="Filter by repository" onChange={(e) => setSearch({ repo: e.target.value })}>
                    <option value="">All repositories</option>
                    {repos.data!.map((r) => (
                      <option key={r.id} value={r.name}>
                        {r.name}
                      </option>
                    ))}
                  </select>
                </span>
              )}
            </div>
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
              {rawTotal === 0 && <EmptyInbox hasRepos={!!repos.data?.length} importing={importingRepos.length > 0} me={me.data} onPick={() => setPicking(true)} />}
              {rawTotal > 0 && shownTotal === 0 && (
                <div className="empty-card">
                  <Icon name="search" size={32} strokeWidth={1.25} />
                  <strong>No matching pull requests</strong>
                  <span>No open pull requests match the current filter.</span>
                  <button onClick={() => setSearch({ repo: "", q: "" })}>Clear filters</button>
                </div>
              )}
              <Group title="Needs your review" items={fReview} accent />
              <Group title="Updated since your review" items={fUpdated} />
              <Group title="Your pull requests" items={fMine} />
              <Group title="Assigned to you" items={fAssigned} />
              <Group title="Other open pull requests" items={fRecent} />
            </>
          )}
          {state !== "inbox" && prs.data && (
            <>
              {prs.data.length === 0 && (
                <div className="empty-card">
                  <Icon name="git-pull-request" size={32} strokeWidth={1.25} />
                  <strong>No {state === "all" ? "" : `${state} `}pull requests</strong>
                  {state === "open" && (
                    <Link to="/new" className="button">
                      Open a pull request
                    </Link>
                  )}
                </div>
              )}
              {prs.data.length > 0 && fPRs.length === 0 && (
                <div className="empty-card">
                  <Icon name="search" size={32} strokeWidth={1.25} />
                  <strong>No matching pull requests</strong>
                  <button onClick={() => setSearch({ repo: "", q: "" })}>Clear filters</button>
                </div>
              )}
              {fPRs.length > 0 && <ul className="pr-list">{fPRs.map((p) => <PRRow key={p.id} p={p} />)}</ul>}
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

const STATE_ICON: Record<string, IconName> = { draft: "git-pull-request-draft", closed: "git-pull-request-closed", merged: "git-merge" };

function PRRow({ p, item }: { p: PR; item?: InboxItem }) {
  const draft = p.draft && p.state === "open";
  const stateLabel = draft ? "draft" : p.state;
  const stateIcon = STATE_ICON[stateLabel] ?? "git-pull-request";
  const { adds = 0, dels = 0, media = 0 } = p.stats ?? {};
  return (
    <li>
      <Link to="/prs/$id" params={{ id: String(p.id) }}>
        <span className={`state-dot state-${stateLabel}`} aria-hidden>
          <Icon name={stateIcon} size={18} />
        </span>
        <span className="sr-only">{stateLabel} pull request: </span>
        <div className="pr-row-main">
          <div className="row">
            <span className="pr-list-title">{p.title}</span>
            {p.meta?.labels.map((l) => (
              <LabelChip key={l.name} l={l} />
            ))}
          </div>
          <span className="pr-row-meta">
            {p.repo}
            {p.githubNumber > 0 && ` #${p.githubNumber}`} · @{p.author} · {ago(p.updatedAt)}
            {item?.reason && <> · <span className={`reason waiting-${item.waitingOn ?? ""}`}>{item.reason}</span></>}
          </span>
        </div>
        <span className="pr-row-side">
          {adds + dels > 0 && (
            <span className="pr-size" title="Lines added and deleted" aria-label={`${plural(adds, "addition")}, ${plural(dels, "deletion")}`}>
              <span className="add">+{adds}</span>
              <span className="del">−{dels}</span>
            </span>
          )}
          {draft && <span className="pill">Draft</span>}
          {item && item.approvals > 0 && (
            <span className="pill pr-verdict good" title={plural(item.approvals, "approval")} aria-label={plural(item.approvals, "approval")}>
              <Icon name="check" size={13} />
              Approved{item.approvals > 1 && ` ${item.approvals}`}
            </span>
          )}
          {item && item.changesRequested > 0 && (
            <span className="pill pr-verdict bad" title="Changes requested" aria-label={`${item.changesRequested} changes requested`}>
              <Icon name="x" size={13} />
              Changes requested{item.changesRequested > 1 && ` ${item.changesRequested}`}
            </span>
          )}
          {item && item.openThreads > 0 && (
            <span className="pill pr-count" title="Unresolved threads" aria-label={plural(item.openThreads, "unresolved thread")}>
              <Icon name="message-square" size={13} />
              {item.openThreads}
            </span>
          )}
          {media > 0 && (
            <span className="pill pr-count" title="Videos, images and diagrams" aria-label={plural(media, "media attachment")}>
              <Icon name="film" size={13} />
              {media}
            </span>
          )}
        </span>
      </Link>
      {item?.updatedSinceReview && item.lastReviewed && (
        <Link className="button small accent-btn pr-row-since" to="/prs/$id" params={{ id: String(p.id) }} search={{ since: item.lastReviewed }}>
          Review new changes
        </Link>
      )}
    </li>
  );
}

const repoNameOK = /^[A-Za-z0-9._-]+$/;
const repoNameRule = "Use letters, numbers, dots, hyphens or underscores, without spaces.";

function sentence(msg: string) {
  return msg ? msg[0].toUpperCase() + msg.slice(1) : msg;
}

function focusHostedName() {
  const input = document.getElementById("hosted-name");
  input?.scrollIntoView({ block: "center" });
  input?.focus();
}

function useLinkGitHub() {
  return useMutation({
    mutationFn: () => api.linkGitHub(location.pathname + location.search),
    onSuccess: (r) => (location.href = r.url),
  });
}

function EmptyInbox({ hasRepos, importing, me, onPick }: { hasRepos: boolean; importing: boolean; me?: Me; onPick: () => void }) {
  const link = useLinkGitHub();
  if (hasRepos && importing)
    return (
      <div className="empty-card" role="status" aria-busy="true">
        <span className="spinner" aria-hidden />
        <strong>Importing open pull requests from GitHub…</strong>
        <span>Pull requests will appear here automatically once discovery finishes.</span>
      </div>
    );
  if (hasRepos)
    return (
      <div className="empty-card">
        <Icon name="inbox" size={32} strokeWidth={1.25} />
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
        <Icon name="folder-git-2" size={32} strokeWidth={1.25} />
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
      <Icon name="folder-git-2" size={32} strokeWidth={1.25} />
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
                {r.importState === "importing" && (
                  <span className="muted" role="status">
                    importing PRs…
                  </span>
                )}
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
  useTitle("New pull request · Unbottle");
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
  }, [branches.data]);
  useEffect(() => {
    if (head && !title) setTitle(head.replace(/^[^/]+\//, "").replace(/[-_]/g, " ").replace(/^./, (c) => c.toUpperCase()));
  }, [head]);

  const repoInfo = repos.data?.find((r) => r.name === repo);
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
        <main className="new-pr open-pr" id="main-content" tabIndex={-1}>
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
    <main className="new-pr open-pr" id="main-content" tabIndex={-1}>
      <h1>Open a pull request</h1>
      <p className="muted">
        {repoInfo?.native
          ? "Import your branch on the repository's Access page first (a git bundle, or unbottle repo push), or push it with Git to the clone URL on the repository's page. "
          : repoInfo?.githubOwner
            ? `Push your branch to GitHub first.${canPublish ? " Unbottle can open the GitHub PR for you." : ""} `
            : "Push your branch first. "}
        Add a walkthrough, video and diagrams once it's created.
      </p>
      <div className="card open-pr-form">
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
          <input
            id="pr-reviewers"
            value={reviewers}
            placeholder={repoInfo?.native ? "@alice, @bob" : "@alice, @bob, org/team"}
            disabled={!repoInfo?.native && (!publish || !canPublish)}
            onChange={(e) => setReviewers(e.target.value)}
          />
          <label />
          <div className="row">
            <label className="check" title={canPublish ? "" : repoInfo?.native ? "Hosted by Unbottle: there's no GitHub copy" : "Needs a linked GitHub account or the Unbottle bot"}>
              <input type="checkbox" checked={publish && canPublish} disabled={!canPublish} onChange={(e) => setPublish(e.target.checked)} /> Open on GitHub
            </label>
            <label className="check">
              <input type="checkbox" checked={draft} disabled={!repoInfo?.native && (!publish || !canPublish)} onChange={(e) => setDraft(e.target.checked)} /> Draft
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
      </div>
    </main>
    </>
  );
}
