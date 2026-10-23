import { useQuery } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { useEffect, useRef, useState, type ReactNode } from "react";
import { api, displayName, type Me } from "../lib/api";
import { announce } from "../lib/identity";
import { ago } from "../lib/util";

// Top bar for the inbox, new-PR and settings pages. The PR page has its own denser header.
export function AppBar() {
  return (
    <header className="app-bar">
      <Link to="/" className="brand">
        <span className="brand-mark" aria-hidden>
          U
        </span>
        Unbottle
      </Link>
      <nav className="app-nav" aria-label="Main">
        <Link to="/" activeProps={{ className: "active" }} activeOptions={{ exact: true }}>
          Inbox
        </Link>
        <Link to="/settings" activeProps={{ className: "active" }}>
          Settings
        </Link>
      </nav>
      <span className="spacer" />
      <Link to="/new" className="button primary">
        New PR
      </Link>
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
      <button ref={button} className="account-btn" onClick={() => setOpen(!open)} title={m.user || name} aria-label={`Account: ${name}`} aria-expanded={open} aria-haspopup="menu">
        {m.profile?.avatarUrl ? <img src={m.profile.avatarUrl} alt="" /> : <span className="avatar-fallback">{name.replace("@", "").slice(0, 1).toUpperCase()}</span>}
      </button>
      {open && (
        <div className="account-menu">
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
                const r = await api.logout();
                announce();
                location.href = r?.logoutUrl || "/";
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
    location.href = "/";
  } catch (e) {
    alert(`Couldn't switch workspace: ${(e as Error).message}`);
  }
}

// IdentityBanner states what limits access right now, instead of an empty page that looks
// like success: no linked GitHub account (WorkOS mode), or access served from an earlier
// verification because the identity provider or GitHub can't be reached.
export function IdentityBanner() {
  const me = useQuery({ queryKey: ["me"], queryFn: api.me, staleTime: 60_000 });
  const m = me.data;
  if (!m) return null;
  const notes: ReactNode[] = [];
  if (m.mode === "workos" && !m.githubLink.linked) notes.push(<LinkGitHubNote key="link" m={m} />);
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

function LinkGitHubNote({ m }: { m: Me }) {
  const [error, setError] = useState("");
  if (!m.githubLink.canLink)
	  return <span>GitHub account not linked. You can use repositories with an Unbottle grant. GitHub linking isn't available here; ask your administrator.</span>;
  return (
    <span>
      <strong>GitHub account not linked.</strong> You can use repositories with an Unbottle grant in {m.tenant.name || m.tenant.slug}. Link your account to
      inherit your GitHub repository permissions.{" "}
      <button
        className="link"
        onClick={async () => {
          try {
            const r = await api.linkGitHub(location.pathname + location.search);
            location.href = r.url;
          } catch (e) {
            setError((e as Error).message);
          }
        }}
      >
        Link GitHub account
      </button>
      {error && <span className="error"> {error}</span>}
    </span>
  );
}
