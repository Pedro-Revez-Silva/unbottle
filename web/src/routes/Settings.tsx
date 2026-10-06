import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Link } from "@tanstack/react-router";
import { useState } from "react";
import { api } from "../lib/api";
import { ago } from "../lib/util";

export function AccountMenu() {
  const me = useQuery({ queryKey: ["me"], queryFn: api.me, staleTime: Infinity });
  const [open, setOpen] = useState(false);
  const m = me.data;
  if (!m) return null;
  return (
    <div className="account">
      <button className="account-btn" onClick={() => setOpen(!open)} title={m.user}>
        {m.profile?.avatarUrl ? <img src={m.profile.avatarUrl} alt="" /> : <span className="avatar-fallback">{m.user.slice(0, 1).toUpperCase()}</span>}
      </button>
      {open && (
        <div className="account-menu" onMouseLeave={() => setOpen(false)}>
          <div className="small">
            Signed in as <strong>@{m.user}</strong>
          </div>
          {!m.auth && <div className="muted small">Single-user dev mode</div>}
          <Link to="/settings" onClick={() => setOpen(false)}>
            Settings & API tokens
          </Link>
          {m.auth && (
            <button
              className="link"
              onClick={async () => {
                await api.logout();
                location.href = "/";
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

export function SettingsPage() {
  const qc = useQueryClient();
  const me = useQuery({ queryKey: ["me"], queryFn: api.me, staleTime: Infinity });
  const tokens = useQuery({ queryKey: ["tokens"], queryFn: api.tokens, enabled: !!me.data?.auth });
  const [name, setName] = useState("");
  const [created, setCreated] = useState<string | null>(null);
  const create = useMutation({
    mutationFn: () => api.createToken(name),
    onSuccess: (r) => {
      setCreated(r.token);
      setName("");
      qc.invalidateQueries({ queryKey: ["tokens"] });
    },
  });
  const revoke = useMutation({ mutationFn: (id: number) => api.revokeToken(id), onSuccess: () => qc.invalidateQueries({ queryKey: ["tokens"] }) });
  return (
    <div className="new-pr">
      <Link to="/" className="muted">
        ← PRs
      </Link>
      <h1>Settings</h1>
      <h2 className="mt">API tokens</h2>
      <p className="muted">
        For CI and agents. Use with <code>UNBOTTLE_TOKEN=… unbottle …</code> or an <code>Authorization: Bearer</code> header. Tokens act as you. For your own machine,{" "}
        <code>unbottle auth login</code> creates one automatically.
      </p>
      {!me.data?.auth ? (
        <p className="warn">GitHub sign-in isn't configured, so this instance runs in single-user mode without tokens.</p>
      ) : (
        <>
          <form
            className="row"
            onSubmit={(e) => {
              e.preventDefault();
              if (name.trim()) create.mutate();
            }}
          >
            <input value={name} placeholder="Token name, e.g. GitHub Actions" onChange={(e) => setName(e.target.value)} />
            <button className="primary" disabled={!name.trim() || create.isPending}>
              Create token
            </button>
          </form>
          {created && (
            <div className="token-created">
              <p className="small">Copy it now; it won't be shown again.</p>
              <code className="token">{created}</code>
              <button className="link" onClick={() => navigator.clipboard.writeText(created)}>
                Copy
              </button>
            </div>
          )}
          <ul className="token-list">
            {tokens.data?.map((t) => (
              <li key={t.id}>
                <strong>{t.name}</strong> <code>{t.prefix}…</code>
                <span className="muted small">
                  created {ago(t.createdAt)} · {t.lastUsedAt ? `used ${ago(t.lastUsedAt)}` : "never used"}
                </span>
                <span className="spacer" />
                <button className="link danger" onClick={() => confirm(`Revoke "${t.name}"?`) && revoke.mutate(t.id)}>
                  Revoke
                </button>
              </li>
            ))}
          </ul>
        </>
      )}
    </div>
  );
}
