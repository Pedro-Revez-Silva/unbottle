import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Outlet, RouterProvider, createRootRoute, createRoute, createRouter } from "@tanstack/react-router";
import { StrictMode } from "react";
import { useQuery } from "@tanstack/react-query";
import { ApiError, api } from "./lib/api";
import { AccountMenu, SettingsPage } from "./routes/Settings";
import { createRoot } from "react-dom/client";
import { useLiveUpdates } from "./lib/util";
import { HomePage, NewPRPage } from "./routes/HomePage";
import { PRPage } from "./routes/PRPage";
import "./styles.css";

const queryClient = new QueryClient({
  defaultOptions: { queries: { staleTime: 10_000, refetchOnWindowFocus: false, retry: 1 } },
});

function Root() {
  const me = useQuery({ queryKey: ["me"], queryFn: api.me, staleTime: Infinity, retry: false });
  if (me.isLoading) return <div className="loading">Loading…</div>;
  if (me.error instanceof ApiError && me.error.status === 401) return <SignIn />;
  if (me.error) return <div className="error">Can't reach Unbottle: {me.error.message}</div>;
  return <SignedIn />;
}

function SignedIn() {
  useLiveUpdates();
  return (
    <>
      <AccountMenu />
      <Outlet />
    </>
  );
}

function SignIn() {
  const next = encodeURIComponent(location.pathname + location.search);
  return (
    <div className="signin">
      <div className="signin-card">
        <h1>Unbottle</h1>
        <p className="muted">Pull requests you can actually read: walkthroughs, video and diagrams on top of GitHub.</p>
        <a className="button primary big" href={`/auth/login?return_to=${next}`}>
          Sign in with GitHub
        </a>
        <p className="muted small">Unbottle acts on GitHub as you, with your repository permissions.</p>
      </div>
    </div>
  );
}

const rootRoute = createRootRoute({ component: Root });
const homeRoute = createRoute({ getParentRoute: () => rootRoute, path: "/", component: HomePage });
const newRoute = createRoute({ getParentRoute: () => rootRoute, path: "/new", component: NewPRPage });
const prRoute = createRoute({
  getParentRoute: () => rootRoute,
  path: "/prs/$id",
  validateSearch: (s: Record<string, unknown>): { since?: string } => (typeof s.since === "string" && s.since ? { since: s.since } : {}),
  component: function PRRoute() {
    const { id } = prRoute.useParams();
    const { since } = prRoute.useSearch();
    return <PRPage key={id} id={Number(id)} since={since} />;
  },
});

const settingsRoute = createRoute({ getParentRoute: () => rootRoute, path: "/settings", component: SettingsPage });
const router = createRouter({ routeTree: rootRoute.addChildren([homeRoute, newRoute, prRoute, settingsRoute]) });

declare module "@tanstack/react-router" {
  interface Register {
    router: typeof router;
  }
}

createRoot(document.getElementById("root")!).render(
  <StrictMode>
    <QueryClientProvider client={queryClient}>
      <RouterProvider router={router} />
    </QueryClientProvider>
  </StrictMode>,
);
