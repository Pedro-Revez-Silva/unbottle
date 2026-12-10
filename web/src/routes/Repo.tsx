import { useInfiniteQuery, useQuery } from "@tanstack/react-query";
import { Link, useNavigate, useParams, useRouterState, useSearch } from "@tanstack/react-router";
import { createContext, useCallback, useContext, useEffect, useId, useMemo, useRef, useState, type ReactNode } from "react";
import { AppBar } from "../components/AppBar";
import { CodeView } from "../components/CodeView";
import { Icon, type IconName } from "../components/Icons";
import { ApiError, api, type History, type RepoBlob, type RepoInfo, type Refs, type Tree, type TreeEntry } from "../lib/api";
import { changesApi } from "../lib/changes";
import { VisibilityBadge } from "./Publications";
import { labApi } from "../lib/lab";
import { ago, bytes, short, useTitle } from "../lib/util";
import "./repo.css";

// Links within a repository share a route; only an identical location counts as the current
// page (otherwise every file link would announce itself as the current page).
export const exactly = { exact: true, includeSearch: true } as const;

export type CodeSearch = { rev?: string; path?: string; file?: string };
export type HistorySearch = { rev?: string; path?: string };

// A full commit ID: content addressed by it never changes, so it is cached for good.
export const isCommit = (rev: string) => /^[0-9a-f]{40}$/.test(rev);
const staleFor = (rev: string) => (isCommit(rev) ? Infinity : 10_000);
export const branchRev = (name: string) => (isCommit(name) ? `refs/heads/${name}` : name);
const defaultRev = (r: RepoInfo) => branchRev(r.defaultBranch);
const definitive = (e: unknown) => e instanceof ApiError && (e.status === 404 || e.status === 503);
const notFound = new ApiError(404, "not found");

export type RepoSource = {
  key: readonly unknown[];
  fresh?: boolean;
  refs: () => Promise<Refs>;
  tree: (rev: string, path: string) => Promise<Tree>;
  blob: (rev: string, path: string) => Promise<RepoBlob>;
  history: (rev: string, path: string, cursor?: string) => Promise<History>;
  codeRoute: string;
  historyRoute: string;
  params: Record<string, string>;
};

const SourceContext = createContext<RepoSource | undefined>(undefined);
export const RepoSourceProvider = SourceContext.Provider;

function useSource() {
  const source = useContext(SourceContext);
  if (!source) throw new Error("Repository pages need a RepoSourceProvider");
  return source;
}

export function memberSource(name: string): RepoSource {
  return {
    key: ["repos", name],
    refs: () => api.refs(name),
    tree: (rev, path) => api.tree(name, rev, path),
    blob: (rev, path) => api.blob(name, rev, path),
    history: (rev, path, cursor) => api.history(name, rev, path, cursor),
    codeRoute: "/repos/$name",
    historyRoute: "/repos/$name/history",
    params: { name },
  };
}

type PlaceProps = { page?: "code" | "history"; search: CodeSearch; replace?: boolean };

function useGo() {
  const source = useSource();
  const navigate = useNavigate();
  return useCallback(
    ({ page = "code", search, replace }: PlaceProps) =>
      navigate({ to: (page === "code" ? source.codeRoute : source.historyRoute) as "/repos/$name", params: source.params as { name: string }, search, replace }),
    [source, navigate],
  );
}

function At({ page = "code", search, children, ...rest }: { page?: "code" | "history"; search?: CodeSearch; children: ReactNode; className?: string; title?: string; "aria-label"?: string }) {
  const source = useSource();
  return (
    <Link activeOptions={exactly} to={(page === "code" ? source.codeRoute : source.historyRoute) as "/repos/$name"} params={source.params as { name: string }} search={search ?? {}} {...rest}>
      {children}
    </Link>
  );
}

const unkept = { staleTime: 0, gcTime: 0 };
const caching = (source: RepoSource, rev?: string) => (source.fresh ? unkept : rev === undefined ? {} : { staleTime: staleFor(rev) });

function useSourceRefs(place: readonly string[], enabled = true) {
  const source = useSource();
  return useQuery({ queryKey: source.fresh ? [...source.key, "refs", ...place] : [...source.key, "refs"], queryFn: source.refs, enabled, ...caching(source) });
}

export function useRepo(name: string) {
  return useQuery({ queryKey: ["repos", name, "info"], queryFn: () => api.repo(name) });
}

// The directory of repositories this person can read: GitHub mirrors and hosted ones.
export function RepoDirectoryPage() {
  useTitle("Repositories · Unbottle");
  const repos = useQuery({ queryKey: ["repos"], queryFn: api.repos });
  return (
    <>
      <AppBar />
      <main className="repo-page" id="main-content" tabIndex={-1}>
        <div className="repo-head">
          <h1>Repositories</h1>
          <span className="spacer" />
          <Link to="/" className="button small" hash="hosted-name">
            Add or create…
          </Link>
        </div>
        <p className="muted small">Every repository you can read in this workspace. Hosted ones live in Unbottle; the others mirror GitHub.</p>
        {repos.isPending && <span className="spinner" aria-label="Loading repositories" />}
        {repos.error && <LoadError what="repositories" error={repos.error} retry={() => repos.refetch()} busy={repos.isFetching} />}
        {repos.data?.length === 0 && (
          <div className="empty-card">
            <strong>No repositories yet</strong>
            <span>Add one from GitHub or create one hosted by Unbottle in the Repositories panel on the Inbox.</span>
            <Link to="/" className="button primary">
              Go to the Inbox
            </Link>
          </div>
        )}
        {!!repos.data?.length && (
          <ul className="repo-dir" aria-label="Repositories">
            {repos.data.map((r) => (
              <li key={r.id}>
                <Link activeOptions={exactly} to="/repos/$name" params={{ name: r.name }}>
                  <span className="repo-name">
                    <strong>{r.name}</strong>
                    {r.view === "published" ? null : r.native ? <span className="tag">hosted</span> : <span className="tag">GitHub mirror</span>}
                    {r.view !== "published" && !r.native && r.authority === "local" && <span className="tag">Unbottle access</span>}
                    <VisibilityBadge visibility={r.visibilityInEffect ?? r.visibility} published={r.view === "published"} />
                  </span>
                  <span className="muted small">
                    {r.view === "published" ? "Published branches only" : r.githubOwner ? `${r.githubOwner}/${r.githubRepo}` : "Hosted by Unbottle"}
                    {r.lastFetched && !r.native && ` · fetched ${ago(r.lastFetched)}`}
                  </span>
                </Link>
              </li>
            ))}
          </ul>
        )}
      </main>
    </>
  );
}

export type RepoTab = "code" | "history" | "branches" | "changes" | "settings" | "access" | "lab";

// The frame shared by every page of one repository: name, origin, clone instructions and tabs.
// Children render only once the repository has loaded.
export function RepoShell({ name, tab, children }: { name: string; tab: RepoTab; children: (r: RepoInfo) => ReactNode }) {
  const repo = useRepo(name);
  const [cloneOpen, setCloneOpen] = useState(false);
  const r = definitive(repo.error) ? undefined : repo.data;
  const cloneId = useId();
  useEffect(() => {
    document.title = `${name} · Unbottle`;
    return () => void (document.title = "Unbottle");
  }, [name]);
  return (
    <>
      <AppBar />
      <main className="repo-page" id="main-content" tabIndex={-1}>
        <p className="small">
          <Link to="/repos" className="back-link" aria-label="← Repositories">
            <Icon name="arrow-left" size={13} />
            Repositories
          </Link>
        </p>
        <div className="repo-head">
          <h1>{name}</h1>
          {r && r.view !== "published" && (r.native ? <span className="tag">hosted by Unbottle</span> : <span className="tag">mirror of {r.githubOwner}/{r.githubRepo}</span>)}
          {r && <VisibilityBadge visibility={r.visibilityInEffect ?? r.visibility} published={r.view === "published"} />}
          {r?.view === "full" && r.visibilityInEffect === "public" && (
            <a className="tag public-link" href={`/public/repos/${r.id}`} title="The public page anyone can open, with or without an account" aria-label="Public page ↗">
              Public page
              <Icon name="arrow-up-right" size={11} />
            </a>
          )}
          {r?.permission && <span className="tag" title="Your permission in this repository">{r.permission}</span>}
          <span className="spacer" />
          {r?.githubUrl && (
            <a className="button small" href={r.githubUrl} target="_blank" rel="noopener noreferrer" aria-label="Open on GitHub ↗">
              Open on GitHub
              <Icon name="arrow-up-right" size={13} />
            </a>
          )}
          {(r?.native || r?.view === "published") && (
            <button className="small" aria-expanded={cloneOpen} aria-controls={cloneId} onClick={() => setCloneOpen(!cloneOpen)}>
              Clone
            </button>
          )}
        </div>
        {r?.description && <p className="repo-desc muted">{r.description}</p>}
        {r?.view === "published" && (
          <p className="muted small published-note" role="note">
            This is the published view of {name}: the branches its writers chose to publish, each at the exact commit they published.
          </p>
        )}
        {(r?.native || r?.view === "published") && cloneOpen && (
          <div id={cloneId} className="inline-panel clone-panel">
            <CloneBox r={r} />
          </div>
        )}
        <RepoTabs name={name} tab={tab} />
        {repo.isPending && <span className="spinner" aria-label="Loading repository" />}
        {repo.error && <LoadError what="this repository" error={repo.error} retry={() => repo.refetch()} busy={repo.isFetching} />}
        {r && children(r)}
      </main>
    </>
  );
}

// The experimental Continuous Lab is offered only when the server enables it, and only on
// repositories hosted by Unbottle with Unbottle's own access grants.
function useLabTab(name: string) {
  const cap = useQuery({ queryKey: ["continuous"], queryFn: labApi.capability, staleTime: Infinity, retry: false });
  const repo = useQuery({ queryKey: ["repos", name, "info"], queryFn: () => api.repo(name), enabled: !!cap.data?.enabled });
  return !!cap.data?.enabled && !!repo.data?.native && repo.data.authority === "local";
}

function useChangesTab(name: string, current: boolean) {
  const cap = useQuery({ queryKey: ["changes", "capability"], queryFn: changesApi.capability, staleTime: Infinity, retry: false });
  const repo = useQuery({ queryKey: ["repos", name, "info"], queryFn: () => api.repo(name), enabled: !!cap.data?.enabled });
  if (!cap.data || !repo.data) return current;
  return cap.data.enabled && repo.data.native && repo.data.authority === "local";
}

export function RepoTabs({ name, tab }: { name: string; tab: RepoTab }) {
  const nav = useRef<HTMLElement>(null);
  const detail = useRepo(name);
  const listed = useQuery({ queryKey: ["repos"], queryFn: api.repos, enabled: false }).data?.find((x) => x.name === name);
  const known = definitive(detail.error) ? undefined : (detail.data ?? listed);
  const published = known?.view !== "full";
  const lab = useLabTab(name) || tab === "lab";
  const changes = useChangesTab(name, tab === "changes");
  // On phones the tabs scroll sideways; keep the current one in view (e.g. Access).
  useEffect(() => {
    const el = nav.current;
    const active = el?.querySelector<HTMLElement>("[aria-current=page]");
    if (el && active && active.offsetLeft + active.offsetWidth > el.clientWidth) el.scrollLeft = active.offsetLeft - 12;
  }, [tab]);
  return (
    <nav className="repo-tabs" aria-label="Repository" ref={nav}>
      <TabLink name={name} tab="code" current={tab}>
        Code
      </TabLink>
      <TabLink name={name} tab="history" current={tab}>
        History
      </TabLink>
      {!published && (
        <TabLink name={name} tab="branches" current={tab}>
          Branches
        </TabLink>
      )}
      {!published && changes && (
        <TabLink name={name} tab="changes" current={tab}>
          Changes
        </TabLink>
      )}
      {!published && (
        <TabLink name={name} tab="settings" current={tab}>
          Settings
        </TabLink>
      )}
      {!published && (
        <TabLink name={name} tab="access" current={tab}>
          Access
        </TabLink>
      )}
      {!published && lab && (
        <TabLink name={name} tab="lab" current={tab}>
          Lab <span className="tag">experimental</span>
        </TabLink>
      )}
    </nav>
  );
}

function TabLink({ name, tab, current, children }: { name: string; tab: RepoTab; current: RepoTab; children: ReactNode }) {
  const to = tab === "code" ? "/repos/$name" : (`/repos/$name/${tab}` as const);
  return (
    <Link to={to} params={{ name }} activeOptions={{ exact: true, includeSearch: false }} className={tab === current ? "active" : undefined} aria-current={tab === current ? "page" : undefined}>
      {children}
    </Link>
  );
}

export function LoadError({ what, error, retry, busy }: { what: string; error: Error; retry: () => void; busy: boolean }) {
  const missing = error instanceof ApiError && error.status === 404;
  const unavailable = error instanceof ApiError && error.status === 503 && error.data.reason === "published_view_unavailable";
  const crowded = error instanceof ApiError && error.status === 503 && error.data.reason === "busy";
  return (
    <div className="empty-card" role="alert">
      <strong>{missing ? "Not found" : unavailable || crowded ? "Temporarily unavailable" : `Couldn't load ${what}`}</strong>
      <span>
        {missing
          ? "It doesn't exist here, or you don't have access to it."
          : unavailable
            ? "The published view of this repository can't be served right now. Try again in a moment."
            : crowded
              ? "Unbottle is busy right now. Try again shortly."
              : error.message}
      </span>
      {!missing && (
        <button onClick={retry} disabled={busy}>
          {busy ? "Retrying…" : "Try again"}
        </button>
      )}
    </div>
  );
}

// Clone and push over HTTPS with an API token as the password. The token never goes in the
// URL (it would be saved in .git/config and shell history); Git asks for it, and the system's
// credential helper can remember it.
export function CloneBox({ r, firstPush }: { r: RepoInfo; firstPush?: boolean }) {
  const url = r.clone.http;
  const branch = r.defaultBranch || "main";
  if ((!r.clone.enabled || !url) && r.view === "published")
    return (
      <div className="clone-box">
        <p className="small">Git access over HTTPS isn't enabled on this server, so the published branches can be read here but not cloned.</p>
      </div>
    );
  if (!r.clone.enabled || !url)
    return (
      <div className="clone-box">
        <p className="small">
          Git access over HTTPS isn't enabled on this server. {r.canWrite ? "Import branches as a Git bundle on the " : "See the "}
          <Link to="/repos/$name/access" params={{ name: r.name }}>
            Access page
          </Link>
          {r.canWrite ? ", or with unbottle repo push." : "."}
        </p>
      </div>
    );
  return (
    <div className="clone-box">
      <CopyField label="Clone URL (HTTPS)" value={url} />
      <p className="small">
        When Git asks for credentials, any username works (for example <code>unbottle</code>); the password is one of your <strong>API tokens</strong>
        {" "}from{" "}
        <Link to="/settings" hash="api-tokens">
          Settings → API tokens
        </Link>
        . Don't put the token in the URL: Git would save it in plain text.
      </p>
      {firstPush ? (
        <ol className="steps small">
          <li>
            In an existing checkout, add this repository as a remote:
            <Command text={`git remote add unbottle ${url}`} />
          </li>
          <li>
            Push your branch; the first one becomes <code>{branch}</code> here:
            <Command text={`git push -u unbottle HEAD:${branch}`} />
          </li>
        </ol>
      ) : (
        <>
          <Command text={`git clone ${url}`} />
          <p className="muted small">
            {r.view === "published"
              ? "This is the published view: you can clone and fetch the published branches, but not push."
              : r.canWrite
                ? "Push branches with git push, then open a pull request here. Protected branches only change through merged pull requests."
                : "You have read access: you can clone and fetch, but not push."}
          </p>
        </>
      )}
    </div>
  );
}

export function Command({ text }: { text: string }) {
  return (
    <span className="copy-field">
      <code className="cmd" tabIndex={0} aria-label={`Command: ${text}`}>
        {text}
      </code>
      <CopyButton text={text} label="Copy command" />
    </span>
  );
}

export function CopyField({ label, value }: { label: string; value: string }) {
  const id = useId();
  return (
    <div className="clone-field">
      <label htmlFor={id} className="repo-form-label">
        {label}
      </label>
      <span className="copy-field">
        <input id={id} readOnly value={value} onFocus={(e) => e.currentTarget.select()} />
        <CopyButton text={value} label={`Copy ${label}`} />
      </span>
    </div>
  );
}

export function CopyButton({ text, label }: { text: string; label: string }) {
  const [state, setState] = useState<"" | "copied" | "failed">("");
  useEffect(() => {
    if (state !== "copied") return;
    const t = setTimeout(() => setState(""), 2000);
    return () => clearTimeout(t);
  }, [state]);
  return (
    <>
      <button
        type="button"
        className="small"
        aria-label={label}
        onClick={() => navigator.clipboard.writeText(text).then(() => setState("copied"), () => setState("failed"))}
      >
        {state === "copied" && <Icon name="check" size={13} />}
        {state === "copied" ? "Copied" : "Copy"}
      </button>
      <span className="sr-only" role="status">
        {state === "copied" ? "Copied" : ""}
      </span>
      {state === "failed" && (
        <span className="field-error" role="alert">
          The browser blocked copying; select the text and copy it.
        </span>
      )}
    </>
  );
}

// ---- Code ----

export function RepoCodePage() {
  const { name } = useParams({ strict: false }) as { name: string };
  const source = useMemo(() => memberSource(name), [name]);
  return (
    <RepoShell name={name} tab="code">
      {(r) => (
        <RepoSourceProvider value={source}>
          <CodeBrowser r={r} />
        </RepoSourceProvider>
      )}
    </RepoShell>
  );
}

export function useRefs(name: string, enabled = true) {
  return useQuery({ queryKey: ["repos", name, "refs"], queryFn: () => api.refs(name), enabled });
}

export function CodeBrowser({ r }: { r: RepoInfo }) {
  const search = useSearch({ strict: false }) as CodeSearch;
  const rev = search.rev || defaultRev(r);
  const file = search.file;
  const path = file ?? search.path ?? "";
  if (r.empty && r.view === "published")
    return search.rev || path ? <LoadError what="this location" error={notFound} retry={() => undefined} busy={false} /> : <NothingPublished />;
  if (r.empty) return <EmptyRepo r={r} />;
  return (
    <section aria-label="Code">
      <CodeToolbar r={r} rev={rev} path={path} file={!!file} />
      {file ? <FileView r={r} rev={rev} path={file} key={`${rev}:${file}`} /> : <TreeView r={r} rev={rev} path={path} />}
    </section>
  );
}

function NothingPublished() {
  return (
    <section className="empty-card" aria-labelledby="unpublished-title">
      <strong id="unpublished-title">Nothing is published</strong>
      <span>No branch of this repository is published right now. When a writer publishes one, it appears here.</span>
    </section>
  );
}

function EmptyRepo({ r }: { r: RepoInfo }) {
  return (
    <section className="empty-card first-push" aria-labelledby="empty-title">
      <strong id="empty-title">This repository is empty</strong>
      {r.native && r.canWrite ? (
        <>
          <span>Push your first branch with Git; its files appear here.</span>
          <div className="inline-panel">
            <CloneBox r={r} firstPush />
          </div>
        </>
      ) : (
        <span>Nothing has been pushed yet. Someone with write access can push the first branch.</span>
      )}
    </section>
  );
}

function CodeToolbar({ r, rev, path, file }: { r: RepoInfo; rev: string; path: string; file: boolean }) {
  const go = useGo();
  const refs = useSourceRefs([rev, file ? "file" : "path", path]);
  const parts = path ? path.split("/") : [];
  return (
    <div className="code-toolbar">
      <RefSelect
        refs={refs.data}
        rev={rev}
        onChange={(next) => go({ search: file ? { rev: next, file: path } : { rev: next, path: path || undefined } })}
      />
      <nav aria-label="Location">
        <ol className="crumbs">
          <li>
            {parts.length ? (
              <At search={{ rev: revParam(r, rev) }}>{r.name}</At>
            ) : (
              <span aria-current="location">{r.name}</span>
            )}
          </li>
          {parts.map((p, i) => {
            const sub = parts.slice(0, i + 1).join("/");
            const last = i === parts.length - 1;
            return (
              <li key={sub}>
                {last ? (
                  <span aria-current="location">{p}</span>
                ) : (
                  <At search={{ rev: revParam(r, rev), path: sub }}>{p}</At>
                )}
              </li>
            );
          })}
        </ol>
      </nav>
      <span className="spacer" />
      <At page="history" search={{ rev: revParam(r, rev), path: path || undefined }} className="small">
        History{path ? " of this path" : ""}
      </At>
    </div>
  );
}

// The default branch stays out of URLs, so shared links follow it unless pinned to a commit.
const revParam = (r: RepoInfo, rev: string) => (rev === defaultRev(r) ? undefined : rev);

function RefSelect({ refs, rev, onChange }: { refs?: Refs; rev: string; onChange: (rev: string) => void }) {
  const branches = refs?.branches ?? [];
  const tags = refs?.tags ?? [];
  const known = branches.some((x) => branchRev(x.name) === rev) || tags.some((x) => x.name === rev);
  return (
    <select aria-label="Branch or tag" value={rev} onChange={(e) => onChange(e.target.value)}>
      {!known && <option value={rev}>{isCommit(rev) ? `Commit ${short(rev)}` : rev}</option>}
      {branches.length > 0 && (
        <optgroup label="Branches">
          {branches.map((b) => (
            <option key={b.name} value={branchRev(b.name)}>
              {b.name}
              {b.default ? " (default)" : ""}
            </option>
          ))}
        </optgroup>
      )}
      {tags.length > 0 && (
        <optgroup label="Tags">
          {tags.map((t) => (
            <option key={t.name} value={t.name}>
              {t.name}
            </option>
          ))}
        </optgroup>
      )}
    </select>
  );
}

// Which commit is shown, with a link that keeps showing exactly this content.
function RevNote({ r, rev, commit, path, file }: { r: RepoInfo; rev: string; commit: string; path: string; file: boolean }) {
  const pinned = isCommit(rev);
  const search = file ? { rev: commit, file: path } : { rev: commit, path: path || undefined };
  return (
    <p className="rev-note" role="note">
      {pinned ? (
        <>
          <span>
            Commit <code className="sha">{short(commit)}</code>: this link always shows the same content.
          </span>
          <At search={file ? { file: path } : { path: path || undefined }}>Go to {r.defaultBranch}</At>
        </>
      ) : (
        <>
          <span>
            <code>{rev}</code> is at <code className="sha">{short(commit)}</code>
          </span>
          <At search={search} title="A link to this exact commit that won't change when the branch moves">
            Permalink
          </At>
        </>
      )}
    </p>
  );
}

function TreeView({ r, rev, path }: { r: RepoInfo; rev: string; path: string }) {
  const source = useSource();
  const tree = useQuery({ queryKey: [...source.key, "tree", rev, path], queryFn: () => source.tree(rev, path), ...caching(source, rev) });
  const heading = useMoveFocus(path);
  const go = useGo();
  // A file's path (an old link, or a folder replaced by a file): show the file instead.
  const isFile = tree.error instanceof ApiError && tree.error.data.reason === "not_a_tree";
  useEffect(() => {
    if (isFile) go({ search: { rev: revParam(r, rev), file: path }, replace: true });
  }, [isFile, go, r, rev, path]);
  if (tree.isPending || isFile) return <TreeSkeleton />;
  if (tree.error) return <LoadError what="this folder" error={tree.error} retry={() => tree.refetch()} busy={tree.isFetching} />;
  const t = tree.data;
  return (
    <>
      <RevNote r={r} rev={rev} commit={t.revision.id} path={path} file={false} />
      <h2 className="sr-only" tabIndex={-1} ref={heading}>
        {path ? `Folder ${path}` : "Files"}
      </h2>
      {t.entries.length === 0 ? (
        <div className="empty-card">
          <strong>This folder is empty</strong>
        </div>
      ) : (
        <ul className="tree-list" aria-label={path ? `Contents of ${path}` : "Files"}>
          {path && (
            <li>
              <At search={{ rev: revParam(r, rev), path: parent(path) }} aria-label="Parent folder">
                <span className="tree-icon" aria-hidden>
                  <Icon name="corner-left-up" size={15} />
                </span>
                <span className="tree-name">..</span>
              </At>
            </li>
          )}
          {t.entries.map((e) => (
            <TreeRow key={e.path} r={r} rev={rev} e={e} />
          ))}
        </ul>
      )}
      {t.truncated && <p className="muted small">This folder has more entries than can be listed here; clone the repository to see them all.</p>}
    </>
  );
}

const parent = (p: string) => p.split("/").slice(0, -1).join("/") || undefined;

const ICON: Record<TreeEntry["type"], IconName> = { tree: "folder", blob: "file", symlink: "corner-up-right", submodule: "folder-git-2" };
const KIND: Record<TreeEntry["type"], string> = { tree: "folder", blob: "file", symlink: "symbolic link", submodule: "submodule" };

function TreeRow({ r, rev, e }: { r: RepoInfo; rev: string; e: TreeEntry }) {
  const inner = (
    <>
      <span className="tree-icon" aria-hidden>
        <Icon name={ICON[e.type]} size={15} />
      </span>
      <span className="tree-name">
        {e.name}
        {e.type === "tree" && "/"}
        <span className="sr-only">, {KIND[e.type]}</span>
      </span>
      {e.type === "blob" && e.size !== undefined && <span className="tree-meta">{bytes(e.size)}</span>}
      {e.type === "symlink" && <span className="tree-meta">link</span>}
      {e.type === "submodule" && <span className="tree-meta">submodule</span>}
    </>
  );
  if (e.type === "submodule")
    return (
      <li>
        <span className="tree-item">{inner}</span>
      </li>
    );
  return (
    <li>
      <At search={e.type === "tree" ? { rev: revParam(r, rev), path: e.path } : { rev: revParam(r, rev), file: e.path }}>{inner}</At>
    </li>
  );
}

function TreeSkeleton() {
  return (
    <ul className="tree-list" aria-busy="true" aria-label="Loading files">
      {[0, 1, 2, 3].map((i) => (
        <li key={i} className="skeleton-row" style={{ height: 38 }}>
          <span className="skeleton" />
        </li>
      ))}
    </ul>
  );
}

// Moves focus to the new location's heading after in-page navigation (not on first load), so
// keyboard and screen reader users land on what they opened rather than on the page body.
function useMoveFocus(key: string) {
  const ref = useRef<HTMLHeadingElement>(null);
  const first = useRef(true);
  const seen = useRef(key);
  useEffect(() => {
    if (!ref.current) return;
    if (first.current) {
      first.current = false;
      seen.current = key;
      return;
    }
    if (seen.current === key) return;
    seen.current = key;
    if (document.activeElement === document.body || !document.activeElement?.isConnected) ref.current.focus();
  });
  return ref;
}

function FileView({ r, rev, path }: { r: RepoInfo; rev: string; path: string }) {
  const source = useSource();
  const blob = useQuery({ queryKey: [...source.key, "blob", rev, path], queryFn: () => source.blob(rev, path), ...caching(source, rev) });
  const hash = useRouterState({ select: (s) => s.location.hash });
  const line = lineAnchor.exec(hash)?.[1];
  const selected = line ? Number(line) : undefined;
  const heading = useMoveFocus(path);
  const go = useGo();
  const isFolder = blob.error instanceof ApiError && blob.error.data.reason === "not_a_blob";
  useEffect(() => {
    if (isFolder) go({ search: { rev: revParam(r, rev), path }, replace: true });
  }, [isFolder, go, r, rev, path]);
  // Bring a linked line into view once the file is on screen.
  useEffect(() => {
    if (selected && blob.data) document.getElementById(`L${selected}`)?.scrollIntoView({ block: "center", inline: "nearest" });
  }, [selected, blob.data]);
  if (blob.isPending || isFolder)
    return (
      <div className="file-box" aria-busy="true">
        <div className="file-head">
          <strong>{path}</strong>
        </div>
        <div className="file-note">
          <span className="spinner" aria-label="Loading file" />
        </div>
      </div>
    );
  if (blob.error) return <LoadError what="this file" error={blob.error} retry={() => blob.refetch()} busy={blob.isFetching} />;
  const b = blob.data;
  return (
    <>
      <RevNote r={r} rev={rev} commit={b.revision.id} path={path} file />
      <div className="file-box">
        <div className="file-head">
          <h2 className="file-title" tabIndex={-1} ref={heading}>
            <strong>{path}</strong>
          </h2>
          <span>{bytes(b.size)}</span>
          {b.kind === "text" && b.text !== undefined && <span>{lineCount(b.text)} lines</span>}
        </div>
        <BlobBody b={b} selected={selected} />
      </div>
    </>
  );
}

function lineCount(text: string) {
  return splitLines(text).length;
}

function splitLines(text: string) {
  const lines = text.split("\n");
  if (lines.length > 1 && lines[lines.length - 1] === "") lines.pop();
  return lines;
}

const lineAnchor = /^L(\d+)$/;

// The server serves only PNG, JPEG, GIF and WebP bytes inline (never SVG or HTML).
const imageLike = /\.(png|jpe?g|gif|webp)$/i;

function BlobBody({ b, selected }: { b: RepoBlob; selected?: number }) {
  if (b.kind === "binary")
    return (
      <div className="file-note">
        <span>Binary file ({bytes(b.size)}); not shown.</span>
        {imageLike.test(b.path) && b.rawUrl && <img className="blob-image" src={`${b.rawUrl}&inline=1`} alt={`Preview of ${b.name}`} />}
        {b.rawUrl && (
          <a className="button small" href={b.rawUrl} download={b.name}>
            Download
          </a>
        )}
      </div>
    );
  if (b.kind === "symlink")
    return (
      <div className="file-note">
        <span>
          Symbolic link to <code>{b.target}</code>. Links aren't followed.
        </span>
      </div>
    );
  if (b.kind === "submodule")
    return (
      <div className="file-note">
        <span>
          Submodule at commit <code>{short(b.oid)}</code>. Its files live in another repository.
        </span>
      </div>
    );
  const text = b.text ?? "";
  if (!text)
    return (
      <div className="file-note">
        <span>This file is empty.</span>
      </div>
    );
  return <TextBody b={b} text={text} selected={selected} />;
}

function TextBody({ b, text, selected }: { b: RepoBlob; text: string; selected?: number }) {
  const lines = useMemo(() => splitLines(text), [text]);
  const shown = useMemo(() => (b.truncated ? new TextEncoder().encode(text).length : 0), [b.truncated, text]);
  return (
    <>
      {b.truncated && (
        <p className="file-note" role="note">
          Showing the first {bytes(shown)} of {bytes(b.size)}. Clone the repository for the whole file.
        </p>
      )}
      <CodeView id={b.oid} path={b.path} lines={lines} selected={selected} />
    </>
  );
}

// ---- History ----

export function RepoHistoryPage() {
  const { name } = useParams({ strict: false }) as { name: string };
  const source = useMemo(() => memberSource(name), [name]);
  return (
    <RepoShell name={name} tab="history">
      {(r) => (
        <RepoSourceProvider value={source}>
          <HistoryBrowser r={r} />
        </RepoSourceProvider>
      )}
    </RepoShell>
  );
}

export function HistoryBrowser({ r }: { r: RepoInfo }) {
  const search = useSearch({ strict: false }) as HistorySearch;
  const go = useGo();
  const source = useSource();
  const rev = search.rev || defaultRev(r);
  const path = search.path ?? "";
  const published = r.view === "published";
  const refs = useSourceRefs([rev, "history", path], !r.empty);
  const history = useInfiniteQuery({
    queryKey: [...source.key, "history", rev, path],
    queryFn: ({ pageParam }) => source.history(rev, path, pageParam || undefined),
    initialPageParam: "",
    getNextPageParam: (last) => last.nextCursor || undefined,
    enabled: !r.empty,
    ...caching(source, rev),
  });
  if (r.empty && published)
    return search.rev || path ? <LoadError what="this location" error={notFound} retry={() => undefined} busy={false} /> : <NothingPublished />;
  if (r.empty)
    return (
      <div className="empty-card">
        <strong>No commits yet</strong>
        <At>See how to push the first branch</At>
      </div>
    );
  const failed = !!history.error && (!history.isFetchNextPageError || definitive(history.error));
  const commits = failed ? [] : (history.data?.pages.flatMap((p) => p.commits) ?? []);
  const none = !failed && !!history.data && commits.length === 0;
  return (
    <section aria-label="History">
      <div className="code-toolbar">
        <RefSelect
          refs={refs.data}
          rev={rev}
          onChange={(next) => go({ page: "history", search: { rev: next, path: path || undefined } })}
        />
        {path && (
          <span className="small">
            Changes to <code>{path}</code> ·{" "}
            <At page="history" search={{ rev: revParam(r, rev) }}>
              whole repository
            </At>
          </span>
        )}
      </div>
      {history.isPending && <TreeSkeleton />}
      {failed && <LoadError what="the history" error={history.error!} retry={() => history.refetch()} busy={history.isFetching} />}
      {none && published && path && <LoadError what="this path" error={notFound} retry={() => undefined} busy={false} />}
      {none && !(published && path) && (
        <div className="empty-card">
          <strong>No commits{path ? " change this path" : ""}</strong>
        </div>
      )}
      {commits.length > 0 && (
        <ul className="commit-list" aria-label="Commits">
          {commits.map((c) => (
            <li key={c.sha}>
              <span className="commit-main">
                <span className="commit-subject">{c.subject}</span>
                <span className="muted small">
                  {c.authorName} · <time dateTime={c.authorDate} title={new Date(c.authorDate).toLocaleString()}>{ago(c.authorDate)}</time>
                </span>
              </span>
              <span className="commit-side">
                <code className="sha" title={c.sha}>
                  {short(c.sha)}
                </code>
                <CopyButton text={c.sha} label={`Copy commit ID ${short(c.sha)}`} />
                <At className="button small" search={path ? { rev: c.sha, path } : { rev: c.sha }} aria-label={`Browse files at ${short(c.sha)}`}>
                  Browse files
                </At>
              </span>
            </li>
          ))}
        </ul>
      )}
      {!failed && history.hasNextPage && (
        <div className="row-end">
          <button onClick={() => history.fetchNextPage()} disabled={history.isFetchingNextPage}>
            {history.isFetchingNextPage ? "Loading…" : "Load older commits"}
          </button>
        </div>
      )}
      {history.isFetchNextPageError && !failed && (
        <p className="field-error" role="alert">
          Couldn't load more commits: {history.error.message}{" "}
          <button className="link small" onClick={() => history.fetchNextPage()}>
            Try again
          </button>
        </p>
      )}
    </section>
  );
}
