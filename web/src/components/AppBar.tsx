import { useQuery } from "@tanstack/react-query";
import { Link, useRouterState } from "@tanstack/react-router";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { api, displayName, type Me } from "../lib/api";
import { announce } from "../lib/identity";
import { ago, useStoredFlag } from "../lib/util";
import { Icon } from "./Icons";

export function AppBar({ compact = false, context, children }: { compact?: boolean; context?: ReactNode; children?: ReactNode }) {
  return (
    <header className={compact ? "app-bar compact" : "app-bar"}>
      <a className="skip-link" href="#main-content">
        Skip to main content
      </a>
      <Link to="/" className="brand">
        <span className="brand-mark" aria-hidden>
          <Icon name="brand" size={22} />
        </span>
        <span className="brand-name">Unbottle</span>
      </Link>
      <nav className="app-nav" aria-label="Main">
        <Link to="/" activeProps={{ className: "active" }} activeOptions={{ exact: true }}>
          Inbox
        </Link>
        <Link to="/repos" className="nav-repos" activeProps={{ className: "nav-repos active" }} activeOptions={{ includeSearch: false }} aria-label="Repositories">
          <span className="nav-long">Repositories</span>
          <span className="nav-short" aria-hidden>
            Repos
          </span>
        </Link>
        <Link to="/settings" className="nav-settings" activeProps={{ className: "nav-settings active" }}>
          Settings
        </Link>
      </nav>
      {context}
      <span className="spacer" />
      {children}
      {!compact && (
        <Link to="/new" className="button primary">
          New PR
        </Link>
      )}
      <AccountMenu />
    </header>
  );
}

export function AccountMenu() {
  const me = useQuery({ queryKey: ["me"], queryFn: api.me, staleTime: Infinity });
  const [open, setOpen] = useState(false);
  const ref = useRef<HTMLDivElement>(null);
  const button = useRef<HTMLButtonElement>(null);
  useEffect(() => {
    if (!open) return;
    const down = (e: MouseEvent) => ref.current && !ref.current.contains(e.target as Node) && setOpen(false);
    const key = (e: KeyboardEvent) => {
      if (e.key !== "Escape") return;
      setOpen(false);
      button.current?.focus();
    };
    document.addEventListener("mousedown", down);
    document.addEventListener("keydown", key);
    return () => {
      document.removeEventListener("mousedown", down);
      document.removeEventListener("keydown", key);
    };
  }, [open]);
  const m = me.data;
  if (!m) return null;
  const name = displayName(m);
  const others = (m.tenants ?? []).filter((t) => t.slug !== m.tenant?.slug);
  return (
    <div className="account" ref={ref}>
      <button ref={button} className="account-btn" onClick={() => setOpen(!open)} title={m.user || name} aria-label={`Account: ${name}`} aria-expanded={open} aria-controls="account-menu">
        {m.profile?.avatarUrl ? <img src={m.profile.avatarUrl} alt="" /> : <span className="avatar-fallback">{name.replace("@", "").slice(0, 1).toUpperCase()}</span>}
      </button>
      {open && (
        <div className="account-menu" id="account-menu">
          <div className="small">
            Signed in as <strong>{name}</strong>
          </div>
          {m.mode === "workos" && (
            <div className="small muted">
              Workspace: <strong>{m.tenant.name || m.tenant.slug}</strong>
            </div>
          )}
          {!m.auth && <div className="muted small">Single-user dev mode</div>}
          {others.map((t) => (
            <button key={t.slug} className="link" onClick={() => switchTo(t.slug)}>
              Switch to {t.name || t.slug}
            </button>
          ))}
          <Link to="/settings" onClick={() => setOpen(false)}>
            Settings & API tokens
          </Link>
          {m.auth && (
            <button
              className="link"
              onClick={async () => {
                try {
                  const r = await api.logout();
                  announce();
                  location.href = r?.logoutUrl || "/";
                } catch (e) {
                  alert(`Couldn't sign out: ${(e as Error).message}`);
                }
              }}
            >
              Sign out
            </button>
          )}
        </div>
      )}
    </div>
  );
}

async function switchTo(slug: string) {
  try {
    await api.switchTenant(slug);
    announce();
    location.href = "/";
  } catch (e) {
    alert(`Couldn't switch workspace: ${(e as Error).message}`);
  }
}

// IdentityBanner states what limits access right now, instead of an empty page that looks
// like success: no linked GitHub account (WorkOS mode), or access served from an earlier
// verification because the identity provider or GitHub can't be reached. The linking note
// is only shown on the inbox, where repositories are listed, and can be dismissed: pages for
// repositories with Unbottle grants work without GitHub. Degraded-access notes always show.
export function IdentityBanner() {
  const me = useQuery({ queryKey: ["me"], queryFn: api.me, staleTime: 60_000 });
  const path = useRouterState({ select: (s) => s.location.pathname });
  const m = me.data;
  const [dismissed, setDismissed] = useStoredFlag(`unbottle.linkNoteDismissed:${m?.tenant?.slug ?? ""}`, false);
  if (!m) return null;
  const notes: ReactNode[] = [];
  if (m.mode === "workos" && !m.githubLink.linked && path === "/" && !dismissed) notes.push(<LinkGitHubNote key="link" m={m} onDismiss={() => setDismissed(true)} />);
  if (m.identity?.degraded)
    notes.push(
      <span key="id">
        Your workspace membership was last confirmed {ago(m.identity.verifiedAt)}; the identity provider can't be reached. Access continues for at most{" "}
        {m.identity.leaseHours} h after the last confirmation.
      </span>,
    );
  if (m.accessVerifiedAt)
    notes.push(
      <span key="gh">
        GitHub can't confirm your repository access right now; using access verified {ago(m.accessVerifiedAt)} (honoured for up to {m.accessLeaseHours} h).
      </span>,
    );
  if (m.githubLink.stale) notes.push(<span key="stale">Your GitHub session couldn't be refreshed; changes are saved and copied to GitHub later.</span>);
  if (notes.length === 0) return null;
  return (
    <div className="identity-banner" role="status">
      {notes.map((n, i) => (
        <p key={i}>{n}</p>
      ))}
    </div>
  );
}

function LinkGitHubNote({ m, onDismiss }: { m: Me; onDismiss: () => void }) {
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  return (
    <span className="banner-note">
      <span>
        <strong>GitHub account not linked.</strong>{" "}
        {m.githubLink.canLink
          ? `You can use repositories with an Unbottle grant in ${m.tenant.name || m.tenant.slug}. Link GitHub once to use the repositories your GitHub account can access.`
          : "You can use repositories with an Unbottle grant. GitHub linking isn't available on this server."}
      </span>
      {m.githubLink.canLink && (
        <button
          className="small primary"
          disabled={busy}
          onClick={async () => {
            setBusy(true);
            try {
              const r = await api.linkGitHub(location.pathname + location.search);
              location.href = r.url;
            } catch (e) {
              setError((e as Error).message);
              setBusy(false);
            }
          }}
        >
          Link GitHub account
        </button>
      )}
      <button className="ghost small banner-dismiss" onClick={onDismiss} aria-label="Dismiss the GitHub linking note" title="Dismiss">
        <Icon name="x" size={14} />
      </button>
      {error && (
        <span className="field-error" role="alert">
          {error}
        </span>
      )}
    </span>
  );
}
