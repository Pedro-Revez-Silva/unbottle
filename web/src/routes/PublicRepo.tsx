import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useParams } from "@tanstack/react-router";
import { useEffect, useId, useMemo, useState, type ReactNode } from "react";
import { ApiError, type RepoInfo } from "../lib/api";
import { publicApi } from "../lib/publicApi";
import { ThemeButton } from "../components/ThemeToggle";
import { Icon } from "../components/Icons";
import { CodeBrowser, Command, CopyField, HistoryBrowser, LoadError, RepoSourceProvider, type RepoSource } from "./Repo";
import "./repo.css";

const missing = new ApiError(404, "repository not found", { reason: "repo_not_found" });
const isGone = (e: unknown) => e instanceof ApiError && e.status === 404 && e.data.reason === "repo_not_found";
const isUnpublished = (e: unknown) => e instanceof ApiError && e.status === 404 && e.data.reason === "revision_not_found";

function publicSource(id: string, gone: () => void, unpublished: () => void): RepoSource {
  const watch = <T,>(read: Promise<T>) =>
    read.catch((e: unknown) => {
      if (isGone(e)) gone();
      if (isUnpublished(e)) unpublished();
      throw e;
    });
  return {
    key: ["public", id],
    fresh: true,
    refs: () => watch(publicApi.refs(id)),
    tree: (rev, path) => watch(publicApi.tree(id, rev, path)),
    blob: (rev, path) => watch(publicApi.blob(id, rev, path)),
    history: (rev, path, cursor) => watch(publicApi.history(id, rev, path, cursor)),
    codeRoute: "/public/repos/$id",
    historyRoute: "/public/repos/$id/history",
    params: { id },
  };
}

export function PublicMissing() {
  useEffect(() => void (document.title = "Unbottle"), []);
  return (
    <div className="public-page">
      <PublicBar />
      <main className="repo-page" id="main-content" tabIndex={-1}>
        <LoadError what="this repository" error={missing} retry={() => undefined} busy={false} />
      </main>
    </div>
  );
}

type PublicTab = "code" | "history";

function PublicBar() {
  const back = encodeURIComponent(location.pathname + location.search);
  return (
    <header className="top-bar public-bar">
      <a className="skip-link" href="#main-content">
        Skip to main content
      </a>
      <span className="brand">
        <span className="brand-mark" aria-hidden>
          <Icon name="brand" size={24} />
        </span>
        <span className="brand-name">Unbottle</span>
      </span>
      <span className="spacer" />
      <ThemeButton />
      <a className="button small" href={`/auth/login?return_to=${back}`}>
        Sign in
      </a>
    </header>
  );
}

function PublicClone({ r }: { r: RepoInfo }) {
  const url = r.clone?.http;
  if (!r.clone?.enabled || !url)
    return (
      <div className="clone-box">
        <p className="small">Git access over HTTPS isn't enabled on this server, so the published branches can be read here but not cloned.</p>
      </div>
    );
  return (
    <div className="clone-box">
      <CopyField label="Clone URL (HTTPS)" value={url} />
      <Command text={`git clone ${url}`} />
      <p className="muted small">No account or password is needed: Git can clone and fetch the published branches, but not push.</p>
    </div>
  );
}

function PublicTabs({ id, tab }: { id: string; tab: PublicTab }) {
  return (
    <nav className="repo-tabs" aria-label="Repository">
      <Link to="/public/repos/$id" params={{ id }} className={tab === "code" ? "active" : undefined} aria-current={tab === "code" ? "page" : undefined}>
        Code
      </Link>
      <Link to="/public/repos/$id/history" params={{ id }} className={tab === "history" ? "active" : undefined} aria-current={tab === "history" ? "page" : undefined}>
        History
      </Link>
    </nav>
  );
}

function PublicShell({ tab, children }: { tab: PublicTab; children: (r: RepoInfo) => ReactNode }) {
  const { id } = useParams({ strict: false }) as { id: string };
  const [goneId, setGoneId] = useState<string>();
  const qc = useQueryClient();
  const source = useMemo(
    () =>
      publicSource(
        id,
        () => setGoneId(id),
        () => void qc.cancelQueries({ queryKey: ["public", id, "refs"] }).then(() => qc.invalidateQueries({ queryKey: ["public", id, "refs"] })),
      ),
    [id, qc],
  );
  const repo = useQuery({ queryKey: ["public", id, "info"], queryFn: () => publicApi.repo(id), retry: false, staleTime: 0, gcTime: 0 });
  const [cloneOpen, setCloneOpen] = useState(false);
  const cloneId = useId();
  const r = repo.error ? undefined : repo.data;
  useEffect(() => {
    document.title = r ? `${r.name} · Unbottle` : "Unbottle";
    return () => void (document.title = "Unbottle");
  }, [r]);
  if (goneId === id || (repo.error instanceof ApiError && repo.error.status === 404)) return <PublicMissing />;
  return (
    <div className="public-page">
      <PublicBar />
      <main className="repo-page" id="main-content" tabIndex={-1}>
        {r && (
          <>
            <div className="repo-head">
              <h1>{r.name}</h1>
              <span className="spacer" />
              <button className="small" aria-expanded={cloneOpen} aria-controls={cloneId} onClick={() => setCloneOpen(!cloneOpen)}>
                Clone
              </button>
            </div>
            {r.description && <p className="repo-desc muted">{r.description}</p>}
            <p className="muted small published-note" role="note">
              This is the public view of {r.name}: the branches its writers chose to publish, each at the exact commit they published.
            </p>
            {cloneOpen && (
              <div id={cloneId} className="inline-panel clone-panel">
                <PublicClone r={r} />
              </div>
            )}
            <PublicTabs id={id} tab={tab} />
          </>
        )}
        {repo.isPending && <span className="spinner" aria-label="Loading repository" />}
        {repo.error && (
          <LoadError what="this repository" error={repo.error instanceof ApiError ? repo.error : new ApiError(0, repo.error.message)} retry={() => repo.refetch()} busy={repo.isFetching} />
        )}
        {r && <RepoSourceProvider value={source}>{children(r)}</RepoSourceProvider>}
      </main>
    </div>
  );
}

export function PublicCodePage() {
  return <PublicShell tab="code">{(r) => <CodeBrowser r={r} />}</PublicShell>;
}

export function PublicHistoryPage() {
  return <PublicShell tab="history">{(r) => <HistoryBrowser r={r} />}</PublicShell>;
}
