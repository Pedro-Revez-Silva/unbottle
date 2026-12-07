// Identity boundary for the open document. Company data in memory (the React Query cache)
// belongs to one signed-in user and workspace. When that ends here or in another tab of
// this browser (sign-out, revocation, another account or workspace signing in), the cache
// is dropped and the page reloads, so the next view comes from a fresh /api/me (which shows
// why sign-in is needed, rather than redirecting away from the reason).

type Cache = { cancelQueries: () => unknown; clear: () => void };

let cache: Cache | undefined;
let current: string | undefined;
let ended = false;
let watching = false;

const channel: BroadcastChannel | undefined =
  typeof BroadcastChannel !== "undefined" ? new BroadcastChannel("unbottle-identity") : undefined;

export function identityKey(m: { userId?: number; tenant?: { slug?: string } }) {
  return `${m.userId ?? 0}:${m.tenant?.slug ?? ""}`;
}

// endView clears identity-scoped data and reloads. Safe to call more than once.
export function endView(qc?: Cache) {
  if (ended) return;
  ended = true;
  const c = qc ?? cache;
  try {
    c?.cancelQueries();
    c?.clear();
  } finally {
    // Tell other tabs to check whether their identity still holds.
    channel?.postMessage({ kind: "changed" });
    location.reload();
  }
}

// recheck asks the server who this browser is now; a different identity, or an auth
// termination (401/403/identity_unverified), ends the current view. Network failures and
// transient 5xx proxy/deploy blips are ignored so unsaved work isn't discarded.
export async function recheck() {
  if (!current || ended) return;
  let res: Response;
  try {
    res = await fetch("/api/me", { cache: "no-store" });
  } catch {
    return;
  }
  if (res.status === 401 || res.status === 403) return endView();
  if (res.status === 503) {
    try {
      const body = (await res.json()) as { reason?: string };
      if (body.reason === "identity_unverified") return endView();
    } catch {
      // Transient 503 from a proxy or deploy restart: ignore.
    }
    return;
  }
  if (!res.ok) return;
  try {
    if (identityKey(await res.json()) !== current) endView();
  } catch {
    // Malformed non-auth response: ignore instead of wiping drafts.
  }
}

// watchIdentity records the identity this document shows and starts watching for changes:
// messages from other tabs, and the tab regaining focus.
export function watchIdentity(qc: Cache, key: string) {
  cache = qc;
  if (current && current !== key) return endView(qc);
  current = key;
  announce();
  if (watching) return;
  watching = true;
  if (channel) channel.onmessage = () => void recheck();
  if (typeof window !== "undefined") {
    window.addEventListener("focus", () => void recheck());
    document.addEventListener("visibilitychange", () => {
      if (document.visibilityState === "visible") void recheck();
    });
  }
}

// announce tells other tabs this browser's identity may have changed (a sign-in, sign-out
// or workspace switch completed here); each checks its own with the server.
export function announce() {
  channel?.postMessage({ kind: "changed" });
}

// Whether this document still shows the identity key named (and its view hasn't ended).
// In-page drafts check it before each request, so they are never sent under a session that
// another tab switched to a different account.
export function stillShowing(key: string) {
  return !ended && current === key;
}
