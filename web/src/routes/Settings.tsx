import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { AppBar } from "../components/AppBar";
import { useState, useSyncExternalStore } from "react";
import { Icon } from "../components/Icons";
import { api, type InventoryRepo, type Me, type WorkspaceMember } from "../lib/api";
import { getTheme, setTheme, subscribeTheme } from "../lib/theme";
import { ago, useTitle } from "../lib/util";

export function SettingsPage() {
  useTitle("Settings · Unbottle");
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
    <>
    <AppBar />
    <main className="new-pr" id="main-content" tabIndex={-1}>
      <div className="settings-head">
        <h1>Settings</h1>
        <ThemeToggle />
      </div>
      {me.data?.mode === "workos" && <GitHubAccount m={me.data} />}
      {me.data?.mode === "workos" && me.data.tenant.role === "admin" && <Inventory selfId={me.data.userId} />}
      {me.data?.mode === "workos" && me.data.tenant.role === "admin" && <AuditExport />}
      <h2 className="mt" id="api-tokens">API tokens</h2>
      <p className="muted">
        For CI and agents. Use with <code>UNBOTTLE_TOKEN=… unbottle …</code> or an <code>Authorization: Bearer</code> header. Tokens act as you
        {me.data?.mode === "workos" && <> in this workspace only, stop working when your membership ends,</>} and expire. For your own machine,{" "}
        <code>unbottle auth login</code> creates one automatically.
      </p>
      {!me.data?.auth ? (
        <p className="warn">GitHub sign-in isn't configured, so this instance runs in single-user mode without tokens.</p>
      ) : (
        <>
          <form
            className="row token-form"
            onSubmit={(e) => {
              e.preventDefault();
              if (name.trim()) create.mutate();
            }}
          >
            <input value={name} aria-label="Token name" placeholder="Token name, e.g. GitHub Actions" onChange={(e) => setName(e.target.value)} />
            <button className="primary" disabled={!name.trim() || create.isPending}>
              {create.isPending ? "Creating…" : "Create token"}
            </button>
          </form>
          {(create.error || revoke.error) && (
            <p className="field-error" role="alert">
              {create.error ? `Couldn't create the token: ${create.error.message}` : `Couldn't revoke the token: ${revoke.error!.message}`}
            </p>
          )}
          {created && (
            <div className="token-created" role="status">
              <p className="small">Copy it now; it won't be shown again.</p>
              <code className="token">{created}</code>
              <div className="row">
                <CopyButton text={created} />
                <button className="link" onClick={() => setCreated(null)}>
                  Done
                </button>
              </div>
            </div>
          )}
          {tokens.isPending && <span className="spinner" aria-label="Loading tokens" />}
          {tokens.error && (
            <p className="field-error" role="alert">
              Couldn't load tokens: {tokens.error.message}
            </p>
          )}
          {tokens.data?.length === 0 && <p className="muted small">No API tokens yet.</p>}
          <ul className="token-list" aria-label="API tokens">
            {tokens.data?.map((t) => (
              <li key={t.id}>
                <strong>{t.name}</strong> <code>{t.prefix}…</code>
                <span className="muted small">
                  created {ago(t.createdAt)} · {t.lastUsedAt ? `used ${ago(t.lastUsedAt)}` : "never used"}
                  {t.expiresAt && <> · expires {new Date(t.expiresAt).toLocaleDateString()}</>}
                </span>
                <span className="spacer" />
                <button className="link danger" disabled={revoke.isPending && revoke.variables === t.id} aria-label={`Revoke ${t.name}`} onClick={() => confirm(`Revoke "${t.name}"? Anything using it stops working.`) && revoke.mutate(t.id)}>
                  {revoke.isPending && revoke.variables === t.id ? "Revoking…" : "Revoke"}
                </button>
              </li>
            ))}
          </ul>
        </>
      )}
    </main>
    </>
  );
}

const THEMES = [
  { value: "dark", label: "Dark", icon: "moon" },
  { value: "light", label: "Light", icon: "sun" },
] as const;

function ThemeToggle() {
  const theme = useSyncExternalStore(subscribeTheme, getTheme);
  return (
    <div className="settings-theme">
      <span className="muted small">Appearance</span>
      <div className="segmented" role="group" aria-label="Appearance">
        {THEMES.map((t) => (
          <button key={t.value} type="button" aria-pressed={theme === t.value} onClick={() => setTheme(t.value)}>
            <Icon name={t.icon} size={13} />
            {t.label}
          </button>
        ))}
      </div>
    </div>
  );
}

function CopyButton({ text }: { text: string }) {
  const [state, setState] = useState<"" | "copied" | "failed">("");
  return (
    <>
      <button
        className="link"
        onClick={() =>
          navigator.clipboard.writeText(text).then(
            () => {
              setState("copied");
              setTimeout(() => setState(""), 2000);
            },
            () => setState("failed"),
          )
        }
      >
        {state === "copied" && <Icon name="check" size={13} />}
        {state === "copied" ? "Copied" : "Copy"}
      </button>
      {state === "failed" && <span className="field-error">The browser blocked copying; select the token and copy it.</span>}
    </>
  );
}

// GitHubAccount links or disconnects the GitHub account whose permissions decide which
// repositories you can see (WorkOS mode).
function GitHubAccount({ m }: { m: Me }) {
  const qc = useQueryClient();
  const link = useMutation({ mutationFn: () => api.linkGitHub("/settings"), onSuccess: (r) => (location.href = r.url) });
  const unlink = useMutation({
    mutationFn: api.unlinkGitHub,
    onSuccess: () => qc.invalidateQueries(),
  });
  return (
    <>
      <h2 className="mt">GitHub account</h2>
      <p className="muted">
        Workspace <strong>{m.tenant.name || m.tenant.slug}</strong>. Repositories from GitHub are shown according to your own GitHub permissions, checked
        regularly; if GitHub can't be reached, access verified in the last {m.accessLeaseHours} h is used.
      </p>
      {m.githubLink.linked ? (
        <>
          <div className="row">
            <span>
              Linked as <strong>@{m.githubLink.login}</strong>
              {m.githubLink.stale && <span className="warn"> · GitHub stopped accepting this connection</span>}
            </span>
            {m.githubLink.canLink && (
              <button className={m.githubLink.stale ? "primary" : ""} disabled={link.isPending} onClick={() => link.mutate()}>
                {link.isPending ? "Opening GitHub…" : "Reconnect GitHub"}
              </button>
            )}
            <button
              className="link danger"
              disabled={unlink.isPending}
              onClick={() => confirm("Disconnect your GitHub account? You'll lose access to GitHub repositories until you link it again.") && unlink.mutate()}
            >
              Disconnect
            </button>
          </div>
          {m.githubLink.canLink && (
            <p className="muted small">
              If GitHub access was revoked or an organization was approved later, reconnect the same GitHub account. Your comments, reviews and
              changes waiting for GitHub stay saved in Unbottle.
            </p>
          )}
        </>
      ) : m.githubLink.canLink ? (
        <>
          <p className="muted small">
            Link once: Unbottle then reads the repositories your GitHub account can access, and you choose which ones to add to this workspace. An
            organization may require its owner to approve Unbottle first.
          </p>
          <button className="primary" disabled={link.isPending} onClick={() => link.mutate()}>
            {link.isPending ? "Opening GitHub…" : "Link GitHub account"}
          </button>
        </>
      ) : (
        <p className="warn">GitHub linking isn't configured on this server, so GitHub repositories aren't available. Repositories with Unbottle grants and hosted repositories still work.</p>
      )}
      {(link.error || unlink.error) && (
        <p className="field-error" role="alert">
          {(link.error ?? unlink.error)!.message}
        </p>
      )}
    </>
  );
}

// Inventory lists the workspace's repositories for workspace administrators: settings
// only, never content. A repository hosted with Unbottle permissions whose administrators
// have all left can be given a new administrator, never the workspace admin themselves.
function Inventory({ selfId }: { selfId: number }) {
  const inv = useQuery({ queryKey: ["repos", "inventory"], queryFn: api.inventory });
  return (
    <>
      <h2 className="mt">Workspace repositories</h2>
      <p className="muted">
        As a workspace administrator you see which repositories exist and how access to them is decided. Your role doesn't give you access to their
        content.
      </p>
      {inv.isPending && <span className="spinner" aria-label="Loading workspace repositories" />}
      {inv.error && (
        <p className="field-error" role="alert">
          Couldn't load workspace repositories: {inv.error.message}
        </p>
      )}
      {inv.data?.repos.length === 0 && <p className="muted small">No repositories in this workspace yet.</p>}
      <ul className="token-list" aria-label="Workspace repositories">
        {inv.data?.repos.map((r) => (
          <li key={r.name}>
            <strong>{r.name}</strong>
            <span className="muted small">
              {r.native ? "hosted by Unbottle" : r.githubRepo} · {r.authority === "local" ? `Unbottle permissions, ${r.activeAdmins} active admin${r.activeAdmins === 1 ? "" : "s"}` : "GitHub permissions"}
              {r.transport === "bot" && " · copies via bot"}
              {r.identityConflict && " · GitHub identity conflict"}
            </span>
            <span className="spacer" />
            {r.authority === "local" && r.activeAdmins === 0 && <Recover repo={r} members={(inv.data?.members ?? []).filter((m) => m.userId !== selfId)} />}
          </li>
        ))}
      </ul>
    </>
  );
}

function Recover({ repo, members }: { repo: InventoryRepo; members: WorkspaceMember[] }) {
  const qc = useQueryClient();
  const [uid, setUid] = useState(0);
  const recover = useMutation({
    mutationFn: () => api.recoverAdmin(repo.name, uid, repo.name),
    onSuccess: () => qc.invalidateQueries({ queryKey: ["repos"] }),
  });
  return (
    <span className="row">
      <select aria-label={`New administrator for ${repo.name}`} value={uid} onChange={(e) => setUid(Number(e.target.value))}>
        <option value={0}>Appoint an administrator…</option>
        {members.map((m) => (
          <option key={m.userId} value={m.userId}>
            {m.name || m.login || m.email || `user ${m.userId}`}
          </option>
        ))}
      </select>
      <button disabled={!uid || recover.isPending} onClick={() => confirm(`Make this member an administrator of ${repo.name}?`) && recover.mutate()}>
        Appoint
      </button>
      {recover.error && (
        <span className="field-error" role="alert">
          {recover.error.message}
        </span>
      )}
    </span>
  );
}

// AuditExport downloads this workspace's audit trail (workspace administrators only; the
// server enforces it). Each download holds at most 100 000 entries; a longer log continues
// from the "nextAfter" ID in the downloaded file's last line (docs/audit-operations.md).
function AuditExport() {
  const [since, setSince] = useState("");
  const [until, setUntil] = useState("");
  const [after, setAfter] = useState("");
  const params = new URLSearchParams();
  if (since) params.set("since", since);
  if (until) params.set("until", until);
  if (/^\d+$/.test(after)) params.set("after", after);
  const query = params.toString();
  const invalid = !!since && !!until && until <= since;
  return (
    <>
      <h2 className="mt">Audit log</h2>
      <p className="muted">
        Sign-ins, access and permission changes, and sync decisions in this workspace: identifiers and outcomes, never tokens or review content. The
        download is a JSON Lines archive with a checksummed last line. If that line says <code>"complete":false</code>, download again starting after
        its <code>nextAfter</code> ID.
      </p>
      <div className="row">
        <label className="check">
          From <input type="date" aria-label="Audit export from" value={since} onChange={(e) => setSince(e.target.value)} />
        </label>
        <label className="check">
          Until <input type="date" aria-label="Audit export until (exclusive)" value={until} onChange={(e) => setUntil(e.target.value)} />
        </label>
        <label className="check">
          After ID <input inputMode="numeric" aria-label="Audit export after entry ID" value={after} placeholder="optional" size={8} onChange={(e) => setAfter(e.target.value.trim())} />
        </label>
        {invalid ? (
          <span className="warn small">"Until" must be after "From".</span>
        ) : (
          <a className="button" href={`/api/audit/export${query ? `?${query}` : ""}`} download>
            Download audit log
          </a>
        )}
      </div>
    </>
  );
}
