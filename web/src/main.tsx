import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Outlet, RouterProvider, createRootRoute, createRoute, createRouter, lazyRouteComponent, useRouterState, type ErrorComponentProps } from "@tanstack/react-router";
import { StrictMode, Suspense, lazy, useEffect, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { announce, identityKey, watchIdentity } from "./lib/identity";
import { ApiError, api, type AuthMode, type Me } from "./lib/api";
import { IdentityBanner } from "./components/AppBar";
import { ErrorBoundary } from "./components/ErrorBoundary";
import { PageNotFound, RecoveryPage } from "./components/NotFound";
import { createRoot } from "react-dom/client";
import { useLiveUpdates } from "./lib/util";
import { HomePage, NewPRPage } from "./routes/HomePage";
import "./styles.css";

const queryClient = new QueryClient({
  defaultOptions: { queries: { staleTime: 10_000, refetchOnWindowFocus: false, retry: 1 } },
});

// The PR page (diff, media, review UI) is its own chunk. Deep links start loading it
// alongside /api/me; inbox links preload it, plus the PR and its diff, on hover or focus.
// Not React.lazy: by the time /api/me answers the chunk is usually here, and rendering it
// directly avoids Suspense's fallback and its throttled reveal.
// One attempt per document: browsers may cache a failed module fetch, so recovery is a reload.
let prModule: typeof import("./routes/PRPage") | undefined;
let prLoad: Promise<typeof import("./routes/PRPage")> | undefined;
const loadPRPage = () => (prLoad ??= import("./routes/PRPage").then((m) => (prModule = m)));

function Root() {
  const me = useQuery({ queryKey: ["me"], queryFn: api.me, staleTime: Infinity, retry: false });
  if (me.isLoading)
    return (
      <div className="boot" aria-busy="true">
        <span className="spinner" aria-label="Loading" />
      </div>
    );
  if (me.error instanceof ApiError && me.error.status === 401)
    return <SignIn mode={me.error.data.mode as AuthMode} reason={me.error.data.reason as string} />;
  if (me.error instanceof ApiError && me.error.status === 503 && me.error.data.reason === "identity_unverified")
    return (
      <div className="state-card" role="alert">
        <h1>Can't verify your workspace access</h1>
        <p className="muted">
          Unbottle checks with its sign-in provider that you still belong to this workspace. It can't reach it right now, and your last
          confirmation is too old to rely on. Nothing is shown until it can be confirmed.
        </p>
        <button onClick={() => me.refetch()} disabled={me.isFetching}>
          {me.isFetching ? "Checking…" : "Try again"}
        </button>
      </div>
    );
  if (me.error instanceof ApiError && me.error.status === 403 && me.error.data.reason === "host")
    return (
      <div className="state-card" role="alert">
        <h1>Open Unbottle on localhost</h1>
        <p className="muted">This development server only answers on its loopback address.</p>
      </div>
    );
  if (me.error)
    return (
      <div className="state-card" role="alert">
        <h1>Can't reach Unbottle</h1>
        <p className="error">{me.error.message}</p>
        <button onClick={() => me.refetch()} disabled={me.isFetching}>
          {me.isFetching ? "Retrying…" : "Try again"}
        </button>
      </div>
    );
  return <SignedIn />;
}

function SignedIn() {
  useLiveUpdates();
  const qc = useQueryClient();
  const me = useQuery({ queryKey: ["me"], queryFn: api.me, staleTime: Infinity });
  useEffect(() => {
    if (me.data) watchIdentity(qc, identityKey(me.data));
  }, [qc, me.data]);
  return (
    <div className="signed-in">
      <IdentityBanner />
      <Outlet />
    </div>
  );
}

function SignIn({ mode, reason }: { mode?: AuthMode; reason?: string }) {
  const next = encodeURIComponent(location.pathname + location.search);
  // This browser has no valid session: other open tabs re-check theirs.
  useEffect(() => announce(), []);
  const workos = mode === "workos";
  return (
    <div className="signin">
      <div className="signin-card">
        <h1>Unbottle</h1>
        <p className="muted">Pull requests you can actually read: walkthroughs, video and diagrams on top of GitHub.</p>
        {reason === "not_member" && (
          <p className="warn" role="alert">
            Your access to this workspace has ended. If that's unexpected, ask your administrator.
          </p>
        )}
        <a className="button primary big" href={`/auth/login?return_to=${next}`}>
          {workos ? "Sign in to Unbottle" : "Sign in with GitHub"}
        </a>
        <p className="muted small">
          {workos
            ? "Use any sign-in method this server offers. Workspace membership is checked after sign-in, and each repository keeps its own permissions: GitHub's or grants in Unbottle."
            : "Unbottle acts on GitHub as you, with your repository permissions."}
        </p>
      </div>
    </div>
  );
}

function PageFallback() {
  return (
    <div className="boot" aria-busy="true">
      <span className="spinner" aria-label="Loading" />
    </div>
  );
}

const PublicMissing = lazy(() => import("./routes/PublicRepo").then((m) => ({ default: m.PublicMissing })));
function useInPublicView() {
  return useRouterState({
    select: (s) => s.location.pathname.startsWith("/public/") || s.matches.some((m) => m.routeId === publicRepoRoute.id || m.routeId === publicHistoryRoute.id),
  });
}

function Shell() {
  return useInPublicView() ? <Outlet /> : <Root />;
}

function NotFound() {
  if (!useInPublicView()) return <PageNotFound />;
  return (
    <Suspense fallback={<PageFallback />}>
      <PublicMissing />
    </Suspense>
  );
}

const rootRoute = createRootRoute({ component: Shell, notFoundComponent: NotFound });
const homeView = (v: unknown) => (v === "inbox" || v === "open" || v === "closed" || v === "merged" || v === "all" ? v : undefined);
const homeRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/",
  validateSearch: (s: Record<string, unknown>): { view?: "inbox" | "open" | "closed" | "merged" | "all"; repo?: string; q?: string } => ({
    view: homeView(s.view),
    repo: typeof s.repo === "string" && s.repo ? s.repo : undefined,
    q: typeof s.q === "string" && s.q ? s.q : undefined,
  }),
  component: HomePage,
});
const newRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/new",
  validateSearch: (s: Record<string, unknown>): { repo?: string } => (typeof s.repo === "string" && s.repo ? { repo: s.repo } : {}),
  component: NewPRPage,
});
const prRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/prs/$id",
  validateSearch: (s: Record<string, unknown>): { since?: string } => (typeof s.since === "string" && s.since ? { since: s.since } : {}),
  loaderDeps: ({ search }) => ({ since: search.since }),
  loader: ({ params, deps }) => {
    // Failures surface in the route component.
    loadPRPage().catch(() => {});
    // Only prefetch once signed in: a 401 from a data request would redirect to GitHub
    // instead of showing the sign-in page.
    if (!queryClient.getQueryData<Me>(["me"])) return;
    const id = Number(params.id);
    void queryClient.ensureQueryData({ queryKey: ["pr", id], queryFn: () => api.pr(id) }).then((p) => {
      if (deps.since || !p) return;
      return queryClient.prefetchQuery({ queryKey: ["diff", id, p.headSha, p.mergeBase], queryFn: () => api.diff(id, { from: p.mergeBase, to: p.headSha }), staleTime: Infinity });
    }).catch(() => {});
  },
  component: function PRRoute() {
    const { id } = prRoute.useParams();
    const { since } = prRoute.useSearch();
    const [mod, setMod] = useState(prModule);
    const [failed, setFailed] = useState(false);
    useEffect(() => {
      if (!mod) loadPRPage().then(setMod, () => setFailed(true));
    }, [mod]);
    if (failed)
      return (
        <RecoveryPage title="Couldn't load the review page" detail="The download was interrupted, possibly by a network problem or a new Unbottle release. Reloading fetches it again.">
          <button className="primary" onClick={() => location.reload()}>
            Reload page
          </button>
        </RecoveryPage>
      );
    if (!mod) return <PageFallback />;
    return <mod.PRPage key={id} id={Number(id)} since={since} />;
  },
});

const settingsRoute = createRoute({ getParentRoute: () => rootRoute, path: "/settings", component: lazyRouteComponent(() => import("./routes/Settings"), "SettingsPage") });
const repoAccessRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/repos/$name/access",
  component: lazyRouteComponent(() => import("./routes/RepoAccess"), "RepoAccessPage"),
});
// Repository pages share one chunk. Code locations live in the query string (rev, path or
// file) so branch names with slashes stay unambiguous; a full commit ID pins a permalink.
const text = (v: unknown) => (typeof v === "string" && v ? v : undefined);
const loadRepo = (page: "RepoDirectoryPage" | "RepoCodePage" | "RepoHistoryPage") => lazyRouteComponent(() => import("./routes/Repo"), page);
const loadRepoSettings = (page: "RepoBranchesPage" | "RepoSettingsPage") => lazyRouteComponent(() => import("./routes/RepoSettings"), page);
const reposRoute = createRoute({ getParentRoute: () => rootRoute, path: "/repos", component: loadRepo("RepoDirectoryPage") });
const repoRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/repos/$name",
  validateSearch: (s: Record<string, unknown>): { rev?: string; path?: string; file?: string } => {
    const file = text(s.file);
    return { rev: text(s.rev), ...(file ? { file } : { path: text(s.path) }) };
  },
  component: loadRepo("RepoCodePage"),
});
const repoHistoryRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/repos/$name/history",
  validateSearch: (s: Record<string, unknown>): { rev?: string; path?: string } => ({ rev: text(s.rev), path: text(s.path) }),
  component: loadRepo("RepoHistoryPage"),
});
const repoBranchesRoute = createRoute({ getParentRoute: () => rootRoute, path: "/repos/$name/branches", component: loadRepoSettings("RepoBranchesPage") });
const repoSettingsRoute = createRoute({ getParentRoute: () => rootRoute, path: "/repos/$name/settings", component: loadRepoSettings("RepoSettingsPage") });
// The experimental Continuous Lab is its own chunk, loaded only when opened.
const loadLab = (page: "LabOverviewPage" | "LabChangePage" | "LabCandidatePage" | "LabIntegrationPage") => lazyRouteComponent(() => import("./routes/Lab"), page);
const labRoute = createRoute({ getParentRoute: () => rootRoute, path: "/repos/$name/lab", component: loadLab("LabOverviewPage") });
const labChangeRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/repos/$name/lab/changes/$change",
  validateSearch: (s: Record<string, unknown>): { rev?: string; file?: string } => ({ rev: text(s.rev), file: text(s.file) }),
  component: loadLab("LabChangePage"),
});
const labIntegrationRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/repos/$name/lab/integration",
  validateSearch: (s: Record<string, unknown>): { rev?: string; file?: string } => ({ rev: text(s.rev), file: text(s.file) }),
  component: loadLab("LabIntegrationPage"),
});
const labCandidateRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/repos/$name/lab/candidates/$candidate",
  validateSearch: (s: Record<string, unknown>): { file?: string } => ({ file: text(s.file) }),
  component: loadLab("LabCandidatePage"),
});
const loadChanges = (page: "ChangesPage" | "ChangePage") => lazyRouteComponent(() => import("./routes/Changes"), page);
const changesFilter = (v: unknown) => (v === "mine" || v === "blocked" || v === "overlapping" ? v : undefined);
const changesRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/repos/$name/changes",
  validateSearch: (s: Record<string, unknown>): { target?: string; show?: "mine" | "blocked" | "overlapping"; q?: string; by?: "file"; path?: string } => ({
    target: text(s.target),
    show: changesFilter(s.show),
    q: text(s.q),
    by: s.by === "file" ? "file" : undefined,
    path: text(s.path),
  }),
  component: loadChanges("ChangesPage"),
});
const changeRoute = createRoute({ getParentRoute: () => rootRoute, path: "/repos/$name/changes/$change", component: loadChanges("ChangePage") });
const loadPublic = (page: "PublicCodePage" | "PublicHistoryPage") => lazyRouteComponent(() => import("./routes/PublicRepo"), page);
const publicRepoRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/public/repos/$id",
  caseSensitive: true,
  validateSearch: (s: Record<string, unknown>): { rev?: string; path?: string; file?: string } => {
    const file = text(s.file);
    return { rev: text(s.rev), ...(file ? { file } : { path: text(s.path) }) };
  },
  component: loadPublic("PublicCodePage"),
});
const publicHistoryRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/public/repos/$id/history",
  caseSensitive: true,
  validateSearch: (s: Record<string, unknown>): { rev?: string; path?: string } => ({ rev: text(s.rev), path: text(s.path) }),
  component: loadPublic("PublicHistoryPage"),
});
function RouteError({ reset }: ErrorComponentProps) {
  return (
    <RecoveryPage
      title="Couldn't display this page"
      detail="An unexpected error or interrupted download prevented this view from loading. Try again or reload the page."
    >
      <button className="primary" onClick={() => reset()}>
        Try again
      </button>
      <button onClick={() => location.reload()}>Reload page</button>
    </RecoveryPage>
  );
}

const router = createRouter({
  routeTree: rootRoute.addChildren([
    homeRoute, newRoute, prRoute, settingsRoute, reposRoute, repoRoute, repoHistoryRoute, repoBranchesRoute, repoSettingsRoute, repoAccessRoute,
    labRoute, labChangeRoute, labCandidateRoute, labIntegrationRoute, changesRoute, changeRoute,
    publicRepoRoute,
    publicHistoryRoute,
  ]),
  defaultPreload: "intent",
  // React Query owns data freshness; let every preload reach the loader.
  defaultPreloadStaleTime: 0,
  defaultErrorComponent: RouteError,
  defaultPendingComponent: PageFallback,
});

declare module "@tanstack/react-router" {
  interface Register {
    router: typeof router;
  }
}

createRoot(document.getElementById("root")!).render(
  <StrictMode>
    <ErrorBoundary>
      <QueryClientProvider client={queryClient}>
        <RouterProvider router={router} />
      </QueryClientProvider>
    </ErrorBoundary>
  </StrictMode>,
);
