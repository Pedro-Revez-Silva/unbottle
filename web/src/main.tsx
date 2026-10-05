import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Outlet, RouterProvider, createRootRoute, createRoute, createRouter } from "@tanstack/react-router";
import { StrictMode } from "react";
import { createRoot } from "react-dom/client";
import { useLiveUpdates } from "./lib/util";
import { HomePage, NewPRPage } from "./routes/HomePage";
import { PRPage } from "./routes/PRPage";
import "./styles.css";

const queryClient = new QueryClient({
  defaultOptions: { queries: { staleTime: 10_000, refetchOnWindowFocus: false, retry: 1 } },
});

function Root() {
  useLiveUpdates();
  return <Outlet />;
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

const router = createRouter({ routeTree: rootRoute.addChildren([homeRoute, newRoute, prRoute]) });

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
