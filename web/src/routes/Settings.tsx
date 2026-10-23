import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { AppBar } from "../components/AppBar";
import { useState } from "react";
import { api, type InventoryRepo, type Me, type WorkspaceMember } from "../lib/api";
import { ago } from "../lib/util";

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
    <>
    <AppBar />
    <main className="new-pr">
      <h1>Settings</h1>
      {me.data?.mode === "workos" && <GitHubAccount m={me.data} />}
      {me.data?.mode === "workos" && me.data.tenant.role === "admin" && <Inventory selfId={me.data.userId} />}
      {me.data?.mode === "workos" && me.data.tenant.role === "admin" && <AuditExport />}
      <h2 className="mt">API tokens</h2>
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
            className="row"
            onSubmit={(e) => {
              e.preventDefault();
              if (name.trim()) create.mutate();
            }}
          >
            <input value={name} aria-label="Token name" placeholder="Token name, e.g. GitHub Actions" onChange={(e) => setName(e.target.value)} />
            <button className="primary" disabled={!name.trim() || create.isPending}>
              Create token
            </button>
          </form>
          {created && (
            <div className="token-created">
              <p className="small">Copy it now; it won't be shown again.</p>
              <code className="token">{created}</code>
              <CopyButton text={created} />
            </div>
          )}
          <ul className="token-list">
            {tokens.data?.map((t) => (
              <li key={t.id}>
                <strong>{t.name}</strong> <code>{t.prefix}…</code>
                <span className="muted small">
                  created {ago(t.createdAt)} · {t.lastUsedAt ? `used ${ago(t.lastUsedAt)}` : "never used"}
                  {t.expiresAt && <> · expires {new Date(t.expiresAt).toLocaleDateString()}</>}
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
    </main>
    </>
  );
}

function CopyButton({ text }: { text: string }) {
  const [copied, setCopied] = useState(false);
  return (
    <button
      className="link"
      onClick={() =>
        navigator.clipboard.writeText(text).then(() => {
          setCopied(true);
          setTimeout(() => setCopied(false), 2000);
        })
      }
    >
      {copied ? "Copied ✓" : "Copy"}
    </button>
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
        <div className="row">
          <span>
            Linked as <strong>@{m.githubLink.login}</strong>
          </span>
          <button
            className="link danger"
            disabled={unlink.isPending}
            onClick={() => confirm("Disconnect your GitHub account? You'll lose access to GitHub repositories until you link it again.") && unlink.mutate()}
          >
            Disconnect
          </button>
        </div>
      ) : m.githubLink.canLink ? (
        <button className="primary" disabled={link.isPending} onClick={() => link.mutate()}>
          Link GitHub account
        </button>
      ) : (
        <p className="warn">GitHub linking isn't configured on this server, so GitHub repositories aren't available.</p>
      )}
      {(link.error || unlink.error) && <p className="error">{(link.error ?? unlink.error)!.message}</p>}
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
      {inv.error && <p className="warn">{inv.error.message}</p>}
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
      {recover.error && <span className="warn small">{recover.error.message}</span>}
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
