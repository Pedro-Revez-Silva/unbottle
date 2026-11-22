import type { QueryClient, QueryKey } from "@tanstack/react-query";
import { announceChanges } from "./changes";

export type LiveEvent = { type: string; pr?: number };

// A server event says data changed, possibly after a read of it was already under way, so
// that read can come back with the old state. Invalidating alone doesn't cover it: a query
// still on its first load shares the request already running (React Query only cancels a
// running fetch for a refetch once the query has data), a query nobody watches isn't
// refetched, and when the old answer lands it clears the invalidation. A PR whose GitHub
// copy finished while its page was first loading then kept showing "Open on GitHub".
//
// So reads of exactly the affected keys that are in flight are cancelled first, then
// invalidated. Cancelling reverts to what was cached before that read (shown data stays on
// screen, nothing remounts, and drafts in components are untouched); the invalidation then
// refetches what is displayed, and anything not displayed refetches when it next is.
// Mutations and other queries are not affected.
async function refresh(qc: QueryClient, keys: QueryKey[]) {
  await Promise.all(keys.map((queryKey) => qc.cancelQueries({ queryKey })));
  await Promise.all(keys.map((queryKey) => qc.invalidateQueries({ queryKey })));
}

// Applies one server event to the query cache; returns once the affected reads are restarted.
export function applyLiveEvent(qc: QueryClient, ev: LiveEvent): Promise<void> {
  switch (ev.type) {
    case "repos":
      return refresh(qc, [["repos"], ["prs"]]);
    case "protection":
      announceChanges();
      return refresh(qc, [["status"]]);
    case "pr":
      return refresh(qc, [["prs"], ["pr", ev.pr], ["status", ev.pr], ["sync", ev.pr]]);
    case "status":
      return refresh(qc, [["status", ev.pr]]);
    case "comments":
      return refresh(qc, [["comments", ev.pr], ["reviews", ev.pr], ["status", ev.pr]]);
    case "media":
      return refresh(qc, [["media", ev.pr]]);
    case "sync":
      // A sync job changed state: refresh the PR's sync summary and the badges on its
      // comments and reviews. Completed jobs also send the specific event.
      return refresh(qc, [["sync", ev.pr], ["comments", ev.pr], ["reviews", ev.pr], ["syncOverview"]]);
    case "access":
      // Repository access changed for this person: nothing fetched under the old access may
      // stay on screen. Every query refetches from scratch (a revoked review becomes "not
      // found").
      return qc.resetQueries();
    case "walkthrough":
      return refresh(qc, [["walkthrough", ev.pr], ["proposals", ev.pr]]);
    case "changes":
      announceChanges();
      return Promise.resolve();
    case "checks":
      announceChanges();
      return refresh(qc, [["status"], ["checks"]]);
  }
  return Promise.resolve();
}
