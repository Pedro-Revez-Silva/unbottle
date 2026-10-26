import { keepPreviousData, useMutation, useQuery, useQueryClient, type QueryClient } from "@tanstack/react-query";
import { Link, useBlocker, useNavigate, useParams, useSearch } from "@tanstack/react-router";
import { useEffect, useId, useMemo, useRef, useState, useSyncExternalStore, type ReactNode } from "react";
import { ApiError, api, type Me, type RepoInfo } from "../lib/api";
import { Autosave, type Draft, type SaveState, type Snapshot } from "../lib/autosave";
import { identityKey, stillShowing } from "../lib/identity";
import {
  demoRules,
  describeRule,
  labApi,
  newKey,
  parseRules,
  reasonOf,
  ruleKindLabel,
  shortRev,
  baseLabel,
  workflowOf,
  type Candidate,
  type Change,
  type Conflict,
  type FileMode,
  type IntegrationConflict,
  type IntegrationHead,
  type Lab,
  type LabFile,
  type Manifest,
  type Policy,
  type Release,
  type Resolution,
  type Rule,
  type SaveResult,
  type Workflow,
} from "../lib/lab";
import { lineDiff } from "../lib/linediff";
import { ago, bytes } from "../lib/util";
import { CopyButton, LoadError, RepoShell } from "./Repo";
import "./lab.css";

// Continuous Lab (experimental). A separate history of whole-file revisions attached to a
// repository hosted by Unbottle; it never touches the repository's Git branches. People edit
// private workspaces (autosaved as durable revisions), explicitly share exact revisions,
// compose immutable candidates from shared revisions, run the server's declarative checks and
// promote a passing candidate to the lab's release channel. The server enforces permissions
// and privacy; the controls here only follow the permission it reports.

const POLL = 5_000;
const k = (repo: string, ...rest: unknown[]) => ["lab", repo, ...rest];

// Explanations for the server's refusal reasons (contract v1).
const EXPLAIN: Record<string, string> = {
  continuous_disabled: "The Continuous Lab is turned off on this server.",
  stale_channel: "The lab's channel moved since this page loaded. Refresh, then compose a new candidate on the current channel version.",
  policy_stale: "The configured checks changed after this candidate was composed. Compose a new candidate: it binds the current checks.",
  stale_policy_version: "Someone changed the configured checks meanwhile. Your text is kept: reload the current checks, then apply your edit again.",
  policy_missing: "This candidate's policy version has no checks. An administrator must configure at least one rule, then compose a new candidate.",
  not_validated: "Run the configured checks on this candidate before promoting it.",
  validation_failed: "The latest run of the configured checks failed; promotion needs a passing run.",
  dependency_missing: "An input depends on another change's revision that isn't included. Add that exact revision as an input too.",
  dependency_mismatch: "An input depends on a different revision of another change than the one selected. Choose the revision it depends on.",
  conflict: "These revisions change the same files in different ways. Nothing was saved and the inputs are unchanged.",
  lab_exists: "This repository already has a lab. Reload to open it.",
  not_eligible: "Only repositories hosted by Unbottle with Unbottle access can have a lab.",
  own_change: "That revision belongs to this same change; adopt another change's shared revision.",
  idempotency_mismatch: "This retry key was already used for a different request. Start the action again.",
  forbidden: "You don't have permission for this action.",
  not_found: "It doesn't exist, or it isn't visible to you.",
  too_large: "This exceeds the lab's size limits.",
  integration_conflict: "Development already changed the same files since this revision's base. The first accepted change wins; nothing was integrated.",
  stale_integration: "Development moved again meanwhile. Check against the newest version before rebasing.",
  already_integrated: "This revision, or a later one of the same change, is already part of development.",
  workflow_mismatch: "This lab uses the other workflow, so this action isn't available here.",
  invalid_input: "The server couldn't accept this request as sent.",
};
const explain = (e: unknown) => {
  const r = reasonOf(e);
  return (r && EXPLAIN[r]) || (e instanceof Error ? e.message : String(e));
};

function useMe() {
  return useQuery({ queryKey: ["me"], queryFn: api.me, staleTime: Infinity }).data as Me;
}

function useCapability() {
  return useQuery({ queryKey: ["continuous"], queryFn: labApi.capability, staleTime: Infinity, retry: false });
}

// ---- Shared pieces ----

function RevId({ id, label }: { id: string; label?: string }) {
  return (
    <span className="rev-id">
      <code className="sha" title={id}>
        {shortRev(id)}
      </code>
      <CopyButton text={id} label={`Copy ${label ?? "revision"} ID ${id}`} />
    </span>
  );
}

function Refusal({ error, children }: { error: unknown; children?: ReactNode }) {
  if (!error) return null;
  const r = reasonOf(error);
  return (
    <div className="field-error lab-refusal" role="alert">
      <span>{explain(error)}</span>
      {r && <code className="reason">{r}</code>}
      {children}
    </div>
  );
}

function Experimental() {
  return (
    <span className="tag lab-exp" title="An experimental proof of concept">
      experimental
    </span>
  );
}

function Status({ s }: { s: Candidate["status"] | "error" }) {
  return <span className={`lab-badge lab-${s}`}>{s === "pending" ? "not checked" : s}</span>;
}

function useLab(repo: string, enabled = true) {
  return useQuery({ queryKey: k(repo, "lab"), queryFn: () => labApi.lab(repo), enabled, refetchInterval: POLL, retry: (n, e) => !(e instanceof ApiError && e.status < 500) && n < 1 });
}

// A read that fails after its data was shown (a background refresh, a retry) leaves that data
// on screen with a notice: the page, and any unsent draft it holds, stays. Only an answer
// that says the identity or access is gone (401, 403, 404) replaces it; a 401 also ends the
// whole view (see req), and an access event resets every query.
const authoritative = (e: unknown) => e instanceof ApiError && (e.status === 401 || e.status === 403 || e.status === 404);
function blockingError(q: { data?: unknown; error: Error | null }) {
  return q.error && (q.data === undefined || authoritative(q.error)) ? q.error : null;
}

function RefreshFailed({ what, q }: { what: string; q: { data?: unknown; error: Error | null; isFetching: boolean; refetch: () => unknown } }) {
  if (!q.error || q.data === undefined || authoritative(q.error)) return null;
  return (
    <div className="lab-refresh-failed" role="status">
      <span>
        Couldn't refresh {what} ({q.error.message}). Showing what was loaded; your unsent edits are kept here. It retries on its own.
      </span>
      <button className="small" onClick={() => q.refetch()} disabled={q.isFetching}>
        {q.isFetching ? "Retrying…" : "Try again"}
      </button>
    </div>
  );
}

// Frame for every lab page: capability, eligibility and the lab itself, with the states
// before a lab is usable (off, not eligible, not created, loading, error).
function LabFrame({ r, children }: { r: RepoInfo; children: (lab: Lab) => ReactNode }) {
  const cap = useCapability();
  const eligible = r.native && r.authority === "local";
  const lab = useLab(r.name, !!cap.data?.enabled && eligible);
  if (cap.isPending) return <span className="spinner" aria-label="Loading the Continuous Lab" />;
  const capError = blockingError(cap);
  if (capError || !cap.data) return <LoadError what="the Continuous Lab" error={capError ?? new Error("unavailable")} retry={() => cap.refetch()} busy={cap.isFetching} />;
  if (!cap.data.enabled || reasonOf(lab.error) === "continuous_disabled")
    return (
      <div className="empty-card" role="status">
        <strong>The Continuous Lab is turned off</strong>
        <span>This experimental feature isn't enabled on this server. Nothing here changes the repository.</span>
      </div>
    );
  if (!eligible)
    return (
      <div className="empty-card" role="status">
        <strong>Not available for this repository</strong>
        <span>The Continuous Lab works with repositories hosted by Unbottle that use Unbottle's own access grants.</span>
      </div>
    );
  if (lab.isPending) return <span className="spinner" aria-label="Loading the lab" />;
  if (reasonOf(lab.error) === "lab_not_found") return <LabSetup r={r} error={lab.error as ApiError} />;
  const labError = blockingError(lab);
  if (labError || !lab.data) return <LoadError what="the lab" error={labError ?? new Error("unavailable")} retry={() => lab.refetch()} busy={lab.isFetching} />;
  return (
    <>
      <RefreshFailed what="the lab" q={lab} />
      {children(lab.data)}
    </>
  );
}

function LabSetup({ r, error }: { r: RepoInfo; error: ApiError }) {
  const qc = useQueryClient();
  const cap = useCapability();
  const offered = cap.data?.workflows ?? [];
  const [workflow, setWorkflow] = useState<Workflow>("integration");
  const create = useMutation({
    mutationFn: () => labApi.createLab(r.name, offered.length ? workflow : undefined),
    onSuccess: (lab) => qc.setQueryData(k(r.name, "lab"), lab),
  });
  const canCreate = !!error.data.canCreate;
  const id = useId();
  return (
    <section className="empty-card lab-setup" aria-labelledby="lab-setup-title">
      <strong id="lab-setup-title">Start a Continuous Lab for {r.name}</strong>
      <span>
        This lab stores separate experimental history; ordinary Git branches are unchanged. It starts from an empty snapshot: no Git history is imported.
      </span>
      {canCreate ? (
        <>
          {offered.includes("checkpoints") && offered.includes("integration") && (
            <fieldset className="lab-choice lab-workflow">
              <legend className="small">Workflow (can't be changed later)</legend>
              <label className="check">
                <input type="radio" name={`${id}-wf`} checked={workflow === "integration"} onChange={() => setWorkflow("integration")} />{" "}
                <span>
                  <strong>Integration (recommended)</strong>: people and agents integrate saved revisions into shared development in the order the server accepts them; same-file
                  edits are refused for the later one until resolved. Releases are frozen from development.
                </span>
              </label>
              <label className="check">
                <input type="radio" name={`${id}-wf`} checked={workflow === "checkpoints"} onChange={() => setWorkflow("checkpoints")} />{" "}
                <span>
                  <strong>Checkpoints (earlier flow)</strong>: release candidates are composed from selected shared revisions; there's no shared development head.
                </span>
              </label>
            </fieldset>
          )}
          <button className="primary" onClick={() => create.mutate()} disabled={create.isPending}>
            {create.isPending ? "Creating…" : "Create the lab"}
          </button>
        </>
      ) : (
        <span className="muted small">Only a repository administrator can create the lab.</span>
      )}
      <Refusal error={create.error} />
    </section>
  );
}

function LabHead({ r, lab, title, sub }: { r: RepoInfo; lab: Lab; title: ReactNode; sub?: ReactNode }) {
  return (
    <header className="lab-head">
      <p className="small lab-crumbs">
        <Link to="/repos/$name/lab" params={{ name: r.name }} activeOptions={{ exact: true }}>
          Continuous Lab
        </Link>
        {sub && <> / {sub}</>}
      </p>
      <div className="row">
        <h2>{title}</h2>
        <Experimental />
        <span className="tag" title="Your permission in this repository">
          {lab.permission}
        </span>
        <span className="tag" title="Fixed when the lab was created">
          {workflowOf(lab) === "integration" ? "integration workflow" : "checkpoints workflow"}
        </span>
      </div>
      <p className="muted small lab-note" role="note">
        This lab stores separate experimental history; ordinary Git branches are unchanged.
      </p>
    </header>
  );
}

// ---- Overview ----

export function LabOverviewPage() {
  const { name } = useParams({ strict: false }) as { name: string };
  return <RepoShell name={name} tab="lab">{(r) => <LabFrame r={r}>{(lab) => <Overview r={r} lab={lab} />}</LabFrame>}</RepoShell>;
}

function Overview({ r, lab }: { r: RepoInfo; lab: Lab }) {
  const changes = useQuery({ queryKey: k(r.name, "changes"), queryFn: () => labApi.changes(r.name), refetchInterval: POLL });
  const candidates = useQuery({ queryKey: k(r.name, "candidates"), queryFn: () => labApi.candidates(r.name), refetchInterval: POLL });
  const writer = lab.permission !== "read";
  const admin = lab.permission === "admin";
  const mine = changes.data?.changes.filter((c) => c.isOwner) ?? [];
  const others = changes.data?.changes.filter((c) => !c.isOwner) ?? [];
  const integration = workflowOf(lab) === "integration" ? lab.integration : undefined;
  return (
    <div className="lab">
      <LabHead r={r} lab={lab} title="Continuous Lab" />
      <dl className="lab-status" aria-label="Lab status">
        {integration && (
          <div>
            <dt>Development (integration)</dt>
            <dd>
              <strong>v{integration.version}</strong>
              <RevId id={integration.revision.id} label="development revision" />
              <Link className="small" to="/repos/$name/lab/integration" params={{ name: r.name }} search={{}}>
                History
              </Link>
            </dd>
          </div>
        )}
        <div>
          <dt>Release channel</dt>
          <dd>
            <strong>
              {lab.channel.name} v{lab.channel.version}
            </strong>
            <RevId id={lab.channel.revision.id} label="channel revision" />
          </dd>
        </div>
        <div>
          <dt>Configured checks</dt>
          <dd>
            <strong>{lab.policy.version ? `Policy v${lab.policy.version}` : "None yet"}</strong>
            <span className="muted small">
              {lab.policy.ruleCount} rule{lab.policy.ruleCount === 1 ? "" : "s"}
            </span>
          </dd>
        </div>
        <div>
          <dt>Current release</dt>
          <dd>
            {lab.latestRelease ? (
              <>
                <strong>Release {lab.latestRelease.number}</strong>
                <span className="muted small">promoted {ago(lab.latestRelease.promotedAt)}</span>
              </>
            ) : (
              <strong>None yet</strong>
            )}
          </dd>
        </div>
      </dl>

      {writer && <DemoGuide r={r} lab={lab} />}

      {integration && <IntegrationSummary r={r} lab={lab} head={integration} writer={writer} />}

      <section aria-labelledby="mine-title">
        <div className="section-head">
          <h3 id="mine-title">Your changes</h3>
          <span className="muted small">
            {integration ? "Private workspaces: only you see their saves until you integrate or share an exact revision." : "Private workspaces: only you see their saves until you share an exact revision."}
          </span>
        </div>
        {writer ? <NewChange r={r} lab={lab} /> : <p className="muted small">You have read access: you can view shared work but not create changes.</p>}
        {changes.isPending && <span className="spinner" aria-label="Loading changes" />}
        {changes.error && <LoadError what="changes" error={changes.error} retry={() => changes.refetch()} busy={changes.isFetching} />}
        {changes.data && mine.length === 0 && <p className="muted small">You have no changes in this lab yet.</p>}
        {mine.length > 0 && <ChangeList r={r} changes={mine} label="Your changes" />}
      </section>

      <section aria-labelledby="shared-title">
        <div className="section-head">
          <h3 id="shared-title">Shared by others</h3>
        </div>
        {changes.data && others.length === 0 && <p className="muted small">Nobody else has shared a revision yet.</p>}
        {others.length > 0 && <ChangeList r={r} changes={others} label="Changes shared by others" />}
      </section>

      <section aria-labelledby="cand-title">
        <div className="section-head">
          <h3 id="cand-title">Candidates</h3>
          <span className="muted small">{integration ? "Frozen development versions, checked as a whole." : "Immutable combinations of shared revisions, checked as a whole."}</span>
        </div>
        {writer && changes.data && !integration && <Compose r={r} lab={lab} changes={changes.data.changes} />}
        {candidates.isPending && <span className="spinner" aria-label="Loading candidates" />}
        {candidates.error && <LoadError what="candidates" error={candidates.error} retry={() => candidates.refetch()} busy={candidates.isFetching} />}
        {candidates.data && candidates.data.length === 0 && <p className="muted small">No candidates yet.</p>}
        {!!candidates.data?.length && (
          <ul className="lab-list" aria-label="Candidates">
            {candidates.data.map((c) => (
              <li key={c.id}>
                <Link to="/repos/$name/lab/candidates/$candidate" params={{ name: r.name, candidate: c.id }} className="lab-list-main">
                  <strong>{c.integration ? `Development v${c.integration.version} snapshot` : c.inputs.map((i) => i.title).join(" + ") || "Empty candidate"}</strong>
                  <span className="muted small">
                    {shortRev(c.id)} · on {lab.channel.name} v{c.base.channelVersion} · policy v{c.policy.version} · {ago(c.createdAt)}
                  </span>
                </Link>
                <Status s={c.status} />
              </li>
            ))}
          </ul>
        )}
      </section>

      <PolicySection r={r} lab={lab} admin={admin} />
      <Releases r={r} lab={lab} />
    </div>
  );
}

function ChangeList({ r, changes, label }: { r: RepoInfo; changes: Change[]; label: string }) {
  return (
    <ul className="lab-list" aria-label={label}>
      {changes.map((c) => (
        <li key={c.id}>
          <Link to="/repos/$name/lab/changes/$change" params={{ name: r.name, change: c.id }} search={{}} className="lab-list-main">
            <strong>{c.title || "Untitled change"}</strong>
            <span className="muted small">
              {c.isOwner ? "You" : c.owner.name} · based on {baseLabel(c.base)}
              {c.isOwner && c.headSavedAt ? ` · saved ${ago(c.headSavedAt)}` : ""}
            </span>
          </Link>
          <span className="tag">{c.shared.length ? `${c.shared.length} shared` : "private"}</span>
        </li>
      ))}
    </ul>
  );
}

function NewChange({ r, lab }: { r: RepoInfo; lab: Lab }) {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const [title, setTitle] = useState("");
  const [description, setDescription] = useState("");
  // New work starts from development when the server has it; the release channel stays a choice.
  const integrationLab = workflowOf(lab) === "integration" && !!lab.integration;
  const from = integrationLab ? "integration" : "channel";
  const id = useId();
  const create = useMutation({
    mutationFn: () =>
      labApi.createChange(r.name, {
        title: title.trim(),
        description,
        ...(from === "integration" && lab.integration ? { baseIntegrationVersion: lab.integration.version } : { baseChannelVersion: lab.channel.version }),
      }),
    onSuccess: (c) => {
      qc.invalidateQueries({ queryKey: k(r.name, "changes") });
      navigate({ to: "/repos/$name/lab/changes/$change", params: { name: r.name, change: c.id }, search: {} });
    },
  });
  return (
    <form
      className="inline-panel lab-form"
      aria-label="New change"
      onSubmit={(e) => {
        e.preventDefault();
        if (title.trim()) create.mutate();
      }}
    >
      <div className="lab-field">
        <label htmlFor={`${id}-t`}>Change title</label>
        <input id={`${id}-t`} value={title} onChange={(e) => setTitle(e.target.value)} maxLength={200} required />
      </div>
      <div className="lab-field">
        <label htmlFor={`${id}-d`}>Description (optional)</label>
        <input id={`${id}-d`} value={description} onChange={(e) => setDescription(e.target.value)} maxLength={2000} />
      </div>
      {integrationLab ? (
        <p className="muted small">
          Starts a private workspace from development v{lab.integration!.version} (<code>{shortRev(lab.integration!.revision.id)}</code>).
        </p>
      ) : (
        <p className="muted small">
          Starts a private workspace from {lab.channel.name} v{lab.channel.version} (<code>{shortRev(lab.channel.revision.id)}</code>).
        </p>
      )}
      <div className="row">
        <button className="primary" type="submit" disabled={create.isPending || !title.trim()}>
          {create.isPending ? "Creating…" : "Create change"}
        </button>
      </div>
      <Refusal error={create.error}>
        {["stale_channel", "invalid_input"].includes(reasonOf(create.error) ?? "") && (
          <button type="button" className="small" onClick={() => qc.invalidateQueries({ queryKey: k(r.name, "lab") })}>
            Refresh the lab
          </button>
        )}
      </Refusal>
    </form>
  );
}

// The demonstration: two changes made independently (an API schema and a UI client) whose
// combination fails a cross-file check until the UI is fixed. Ordinary requests, as the
// signed-in person; nothing special on the server.
const SAMPLE_API = `{\n  "name": "notes-api",\n  "version": 2,\n  "endpoints": ["/notes", "/notes/{id}"]\n}\n`;
const SAMPLE_UI = `{\n  "name": "notes-web",\n  "apiVersion": 1,\n  "screens": ["list", "editor"]\n}\n`;

function DemoGuide({ r, lab }: { r: RepoInfo; lab: Lab }) {
  const qc = useQueryClient();
  const integrationLab = workflowOf(lab) === "integration" && !!lab.integration;
  const [open, setOpen] = useState(false);
  const [made, setMade] = useState<Change[]>([]);
  const make = useMutation({
    mutationFn: async () => {
      const out: Change[] = [];
      for (const [title, path, content] of [
        ["API: schema v2", "api/schema.json", SAMPLE_API],
        ["UI: notes client", "web/client.json", SAMPLE_UI],
      ] as const) {
        const c = await labApi.createChange(r.name, {
          title,
          description: "Sample change from the lab demo",
          ...(integrationLab ? { baseIntegrationVersion: lab.integration!.version } : { baseChannelVersion: lab.channel.version }),
        });
        const saved = await labApi.save(r.name, c.id, { expectedHead: c.head!.id, idempotencyKey: newKey(), message: `Sample ${path}`, operations: [{ op: "put", path, mode: "file", content }] });
        await labApi.share(r.name, c.id, saved.revision.id.id);
        out.push(saved.change);
      }
      return out;
    },
    onSuccess: setMade,
    onSettled: () => qc.invalidateQueries({ queryKey: k(r.name, "changes") }),
  });
  const panel = useId();
  return (
    <section className="lab-demo" aria-labelledby="demo-title">
      <div className="row">
        <h3 id="demo-title">Try it</h3>
        <button className="small" aria-expanded={open} aria-controls={panel} onClick={() => setOpen(!open)}>
          {open ? "Hide the walkthrough" : "Show the walkthrough"}
        </button>
      </div>
      {open && (
        <div id={panel} className="inline-panel">
          <ol className="steps small">
            <li>An administrator sets the demo checks under Configured checks: both JSON files valid, and the API's <code>/version</code> equal to the client's <code>/apiVersion</code>.</li>
            <li>
              Create two sample changes, each saved and shared: <code>api/schema.json</code> at version 2 and <code>web/client.json</code> still at apiVersion 1.
            </li>
            {integrationLab ? (
              <>
                <li>Integrate each change into development: different files combine automatically, in the order the server accepts them.</li>
                <li>Freeze that development version as a candidate and run the configured checks: the version check fails for the combination.</li>
                <li>Open the UI change, set apiVersion to 2 (it autosaves), integrate again, freeze the new version: the checks pass. The first candidate stays exactly as it was.</li>
                <li>Two people editing the same file: the second integration is refused with both versions shown; its owner chooses what to keep and rebases.</li>
              </>
            ) : (
              <>
                <li>Compose a candidate from both shared revisions and run the configured checks: the version check fails for the combination.</li>
                <li>Open the UI change, set apiVersion to 2 (it autosaves), share that new revision, compose again: the checks pass. The first candidate stays exactly as it was.</li>
              </>
            )}
            <li>An administrator promotes the passing candidate; download the release's source archive or Git bundle.</li>
          </ol>
          <div className="row">
            <button onClick={() => make.mutate()} disabled={make.isPending}>
              {make.isPending ? "Creating sample changes…" : "Create the two sample changes"}
            </button>
            <span className="muted small">
              Two ordinary changes owned by you, based on {integrationLab ? `development v${lab.integration!.version}` : `${lab.channel.name} v${lab.channel.version}`}, each saved and shared.
            </span>
          </div>
          <Refusal error={make.error} />
          {made.length > 0 && (
            <p className="small" role="status">
              Created and shared:{" "}
              {made.map((c, i) => (
                <span key={c.id}>
                  {i > 0 && ", "}
                  <Link to="/repos/$name/lab/changes/$change" params={{ name: r.name, change: c.id }} search={{}}>
                    {c.title}
                  </Link>
                </span>
              ))}
            </p>
          )}
        </div>
      )}
    </section>
  );
}

// Compose a candidate: for every change with shared revisions, the person picks one exact
// revision (or none). Nothing is preselected, so "the newest" is never chosen silently.
function Compose({ r, lab, changes }: { r: RepoInfo; lab: Lab; changes: Change[] }) {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const shareable = changes.filter((c) => c.shared.length > 0);
  const [picked, setPicked] = useState<Record<string, string>>({});
  const inputs = Object.values(picked).filter(Boolean);
  // One retry key per exact request: a retry after a lost answer reuses it, a different
  // selection or base gets a new one.
  const keyFor = useRef<{ sig: string; key: string } | undefined>(undefined);
  const sig = JSON.stringify([lab.channel.version, [...inputs].sort()]);
  const compose = useMutation({
    mutationFn: () => {
      if (keyFor.current?.sig !== sig) keyFor.current = { sig, key: newKey() };
      return labApi.createCandidate(r.name, { baseChannelVersion: lab.channel.version, inputs, idempotencyKey: keyFor.current.key });
    },
    onSuccess: (c) => {
      qc.invalidateQueries({ queryKey: k(r.name, "candidates") });
      navigate({ to: "/repos/$name/lab/candidates/$candidate", params: { name: r.name, candidate: c.id } });
    },
  });
  const id = useId();
  const titleOf = (rev: string) => shareable.find((c) => c.shared.some((s) => s.revision.id === rev))?.title ?? shortRev(rev);
  const conflicts = (compose.error instanceof ApiError ? (compose.error.data.conflicts as Conflict[] | undefined) : undefined) ?? [];
  return (
    <form
      className="inline-panel lab-form"
      aria-label="Compose a candidate"
      onSubmit={(e) => {
        e.preventDefault();
        if (inputs.length) compose.mutate();
      }}
    >
      <strong>Compose a candidate</strong>
      {shareable.length === 0 ? (
        <p className="muted small">No shared revisions yet. Share a revision from a change to include it.</p>
      ) : (
        <>
          <p className="muted small">
            Base: {lab.channel.name} v{lab.channel.version} (<code>{shortRev(lab.channel.revision.id)}</code>). Choose one exact shared revision per change.
          </p>
          <div className="lab-compose">
            {shareable.map((c) => (
              <div className="lab-field" key={c.id}>
                <label htmlFor={`${id}-${c.id}`}>
                  {c.title || "Untitled change"} <span className="muted">({c.isOwner ? "you" : c.owner.name})</span>
                </label>
                <select id={`${id}-${c.id}`} value={picked[c.id] ?? ""} onChange={(e) => setPicked({ ...picked, [c.id]: e.target.value })}>
                  <option value="">Not included</option>
                  {c.shared.map((s) => (
                    <option key={s.revision.id} value={s.revision.id}>
                      {shortRev(s.revision.id)} · shared {ago(s.sharedAt)}
                      {s.title !== c.title ? ` · “${s.title}”` : ""}
                    </option>
                  ))}
                </select>
              </div>
            ))}
          </div>
          <div className="row">
            <button className="primary" type="submit" disabled={!inputs.length || compose.isPending}>
              {compose.isPending ? "Composing…" : `Compose from ${inputs.length} revision${inputs.length === 1 ? "" : "s"}`}
            </button>
          </div>
        </>
      )}
      <Refusal error={compose.error}>
        {conflicts.length > 0 && (
          <ul className="lab-conflicts lab-conflict-detail" aria-label="Conflicting files">
            {conflicts.map((c) => (
              <li key={c.path}>
                <code>{c.path}</code> · {conflictKind(c.kind)}
                {c.inputs?.length ? ` · ${c.inputs.map(titleOf).join(", ")}` : ""}
              </li>
            ))}
          </ul>
        )}
        {reasonOf(compose.error) === "stale_channel" && (
          <button type="button" className="small" onClick={() => qc.invalidateQueries({ queryKey: k(r.name) })}>
            Refresh the channel
          </button>
        )}
      </Refusal>
    </form>
  );
}

const conflictKind = (kind: Conflict["kind"]) =>
  ({
    both_modified: "both changed it differently",
    modify_delete: "changed on one side, deleted on the other",
    delete_modify: "deleted on one side, changed on the other",
    add_add: "added differently on both sides",
    path_collision: "the combined paths would collide (case or file/folder)",
  })[kind] ?? kind;

// ---- Configured checks (policy) ----

function PolicySection({ r, lab, admin }: { r: RepoInfo; lab: Lab; admin: boolean }) {
  const policy = useQuery({ queryKey: k(r.name, "policy", "current"), queryFn: () => labApi.policy(r.name), refetchInterval: POLL });
  const [editing, setEditing] = useState(false);
  return (
    <section aria-labelledby="policy-title">
      <div className="section-head">
        <h3 id="policy-title">Configured checks</h3>
        <span className="muted small">Declarative rules the server runs on a candidate's files. No repository code is executed.</span>
        <span className="spacer" />
        {admin && policy.data && !editing && (
          <button className="small" onClick={() => setEditing(true)}>
            {policy.data.rules.length ? "Edit checks" : "Set up checks"}
          </button>
        )}
      </div>
      {policy.isPending && <span className="spinner" aria-label="Loading checks" />}
      {policy.error && <LoadError what="the checks" error={policy.error} retry={() => policy.refetch()} busy={policy.isFetching} />}
      {policy.data && (
        <>
          <RuleList rules={policy.data.rules} version={policy.data.version} />
          {policy.data.rules.length === 0 && (
            <p className="muted small">{admin ? "Set at least one rule: candidates can't be validated or promoted without one." : "No checks yet; an administrator sets them. Candidates can't be validated or promoted until then."}</p>
          )}
          {admin && editing && <PolicyEditor r={r} policy={policy.data} lab={lab} close={() => setEditing(false)} />}
        </>
      )}
    </section>
  );
}

function RuleList({ rules, version, results }: { rules: Rule[]; version: number; results?: Map<string, { status: string; message: string }> }) {
  if (!rules.length) return null;
  return (
    <ul className="lab-rules" aria-label={`Checks in policy version ${version}`}>
      {rules.map((rule) => {
        const res = results?.get(rule.id);
        return (
          <li key={rule.id}>
            <span className="lab-rule-main">
              <strong>{ruleKindLabel[rule.kind]}</strong>
              <code className="small">{describeRule(rule)}</code>
              <span className="muted small">id {rule.id}</span>
            </span>
            {res && (
              <span className="lab-rule-result">
                <span className={`lab-badge lab-${res.status}`}>{res.status}</span>
                {res.message && <span className="small">{res.message}</span>}
              </span>
            )}
          </li>
        );
      })}
    </ul>
  );
}

function PolicyEditor({ r, policy, lab, close }: { r: RepoInfo; policy: Policy; lab: Lab; close: () => void }) {
  const qc = useQueryClient();
  const [text, setText] = useState(() => JSON.stringify(policy.rules.length ? policy.rules : [], null, 2));
  const [base, setBase] = useState(policy.version);
  const parsed = useMemo(() => parseRules(text), [text]);
  const id = useId();
  const save = useMutation({
    mutationFn: () => labApi.setPolicy(r.name, base, parsed.rules!),
    onSuccess: (p) => {
      qc.setQueryData(k(r.name, "policy", "current"), p);
      qc.invalidateQueries({ queryKey: k(r.name, "lab") });
      close();
    },
  });
  const add = (rule: Rule) => {
    const cur = parseRules(text).rules ?? [];
    const taken = new Set(cur.map((x) => x.id));
    let n = 1;
    while (taken.has(`${rule.id}-${n}`)) n++;
    setText(JSON.stringify([...cur, { ...rule, id: `${rule.id}-${n}` }], null, 2));
  };
  return (
    <form
      className="inline-panel lab-form"
      aria-label="Edit configured checks"
      onSubmit={(e) => {
        e.preventDefault();
        if (parsed.rules) save.mutate();
      }}
    >
      <p className="small">
        Editing policy v{base} (lab channel v{lab.channel.version}). Saving creates v{base + 1}; candidates composed earlier keep the version they were composed with.
      </p>
      <div className="row" role="group" aria-label="Presets">
        <button type="button" className="small" onClick={() => setText(JSON.stringify(demoRules, null, 2))}>
          Use the demo checks (API and UI versions match)
        </button>
        <button type="button" className="small" onClick={() => add({ id: "exists", kind: "required_path", path: "README.md" })}>
          + File must exist
        </button>
        <button type="button" className="small" onClick={() => add({ id: "json", kind: "json_valid", path: "config.json" })}>
          + Valid JSON
        </button>
        <button type="button" className="small" onClick={() => add({ id: "match", kind: "json_pointer_equal", left: { path: "a.json", pointer: "/version" }, right: { path: "b.json", pointer: "/version" } })}>
          + JSON values match
        </button>
      </div>
      <div className="lab-field">
        <label htmlFor={`${id}-rules`}>Rules (JSON)</label>
        <textarea
          id={`${id}-rules`}
          className="lab-code"
          rows={12}
          spellCheck={false}
          value={text}
          onChange={(e) => setText(e.target.value)}
          aria-invalid={!!parsed.error}
          aria-describedby={`${id}-help`}
        />
        <p id={`${id}-help`} className={parsed.error ? "field-error" : "muted small"} role={parsed.error ? "alert" : undefined}>
          {parsed.error ??
            `${parsed.rules!.length} rule${parsed.rules!.length === 1 ? "" : "s"}. Kinds: required_path {path}, json_valid {path}, json_pointer_equal {left:{path,pointer}, right:{path,pointer}}, blob_hash {path, sha256}.`}
        </p>
      </div>
      <div className="row">
        <button className="primary" type="submit" disabled={!parsed.rules || save.isPending}>
          {save.isPending ? "Saving…" : `Save as policy v${base + 1}`}
        </button>
        <button type="button" onClick={close}>
          Cancel
        </button>
      </div>
      <Refusal error={save.error}>
        {reasonOf(save.error) === "stale_policy_version" && (
          <button
            type="button"
            className="small"
            onClick={async () => {
              const p = await qc.fetchQuery({ queryKey: k(r.name, "policy", "current"), queryFn: () => labApi.policy(r.name), staleTime: 0 });
              setBase(p.version);
              save.reset();
            }}
          >
            Use the current version (v{String((save.error as ApiError).data.version ?? "?")}) and keep my text
          </button>
        )}
      </Refusal>
    </form>
  );
}

function Releases({ r, lab }: { r: RepoInfo; lab: Lab }) {
  const releases = useQuery({ queryKey: k(r.name, "releases"), queryFn: () => labApi.releases(r.name), refetchInterval: POLL });
  return (
    <section aria-labelledby="rel-title">
      <div className="section-head">
        <h3 id="rel-title">Releases</h3>
        <span className="muted small">Promotion moves the lab's release channel. It doesn't deploy anything or change Git branches.</span>
      </div>
      {releases.isPending && <span className="spinner" aria-label="Loading releases" />}
      {releases.error && <LoadError what="releases" error={releases.error} retry={() => releases.refetch()} busy={releases.isFetching} />}
      {releases.data?.length === 0 && <p className="muted small">Nothing promoted yet. The channel is at v{lab.channel.version}.</p>}
      {!!releases.data?.length && (
        <ul className="lab-list" aria-label="Releases">
          {releases.data.map((rel) => (
            <li key={rel.id}>
              <ReleaseSummary r={r} rel={rel} current={lab.latestRelease?.id === rel.id} />
            </li>
          ))}
        </ul>
      )}
    </section>
  );
}

function ReleaseSummary({ r, rel, current }: { r: RepoInfo; rel: Release; current: boolean }) {
  return (
    <div className="lab-release">
      <span className="lab-list-main">
        <strong>
          Release {rel.number} · {rel.channel.name} v{rel.channel.version}
          {current && <span className="tag lab-current">current</span>}
        </strong>
        <span className="muted small">
          by {rel.promotedBy.name} {ago(rel.promotedAt)} · from{" "}
          <Link to="/repos/$name/lab/candidates/$candidate" params={{ name: r.name, candidate: rel.candidate }}>
            {shortRev(rel.candidate)}
          </Link>{" "}
          · policy v{rel.policy.version} · {rel.previousRelease ? `previous ${shortRev(rel.previousRelease)}` : "first release"}
        </span>
        <span className="muted small">
          Archive {rel.artifact.format} · {bytes(rel.artifact.size)} · <code title={rel.artifact.sha256}>{rel.artifact.sha256.slice(0, 19)}…</code>
        </span>
      </span>
      <span className="row">
        <a className="button small" href={labApi.artifactUrl(r.name, rel.id)} download>
          Download source archive
        </a>
        <a className="button small" href={labApi.bundleUrl(r.name, rel.id)} download>
          Download Git bundle
        </a>
      </span>
    </div>
  );
}

// ---- Change page ----

type ChangeSearch = { rev?: string; file?: string };

export function LabChangePage() {
  const { name, change } = useParams({ strict: false }) as { name: string; change: string };
  return (
    <RepoShell name={name} tab="lab">
      {(r) => <LabFrame r={r}>{(lab) => <ChangeView r={r} lab={lab} id={change} key={change} />}</LabFrame>}
    </RepoShell>
  );
}

function ChangeView({ r, lab, id }: { r: RepoInfo; lab: Lab; id: string }) {
  const change = useQuery({ queryKey: k(r.name, "change", id), queryFn: () => labApi.change(r.name, id), refetchInterval: POLL });
  const me = useMe();
  const search = useSearch({ strict: false }) as ChangeSearch;
  if (change.isPending) return <span className="spinner" aria-label="Loading the change" />;
  const changeError = blockingError(change);
  if (changeError || !change.data) return <LoadError what="this change" error={changeError ?? new Error("unavailable")} retry={() => change.refetch()} busy={change.isFetching} />;
  const c = change.data;
  const owner = c.isOwner && !!c.head && lab.permission !== "read";
  return (
    <div className="lab">
      <LabHead r={r} lab={lab} title={c.title || "Untitled change"} sub={<span>{c.isOwner ? "Your change" : `Shared by ${c.owner.name}`}</span>} />
      <RefreshFailed what="this change" q={change} />
      <p className="muted small">
        {c.isOwner ? "Private workspace" : `Owned by ${c.owner.name}; you see only the revisions they shared`} · based on {baseLabel(c.base, lab.channel.name)} (
        <code>{shortRev(c.base.revision.id)}</code>){c.description ? ` · ${c.description}` : ""}
      </p>
      {owner ? (
        <OwnerWorkspace key={`${identityKey(me)}:${c.id}`} r={r} lab={lab} change={c} identity={identityKey(me)} />
      ) : (
        c.isOwner && <p className="muted small" role="note">You have read access now, so this workspace can't be edited.</p>
      )}
      <RevisionList r={r} lab={lab} change={c} canShare={owner} selected={search.rev} />
      {search.rev && <RevisionBrowser r={r} change={c} rev={search.rev} file={search.file} />}
    </div>
  );
}

// A workspace start has no edits of its own; only saved work is offered for integration.
const INTEGRABLE = new Set(["save", "adopt", "rebase"]);

function RevisionList({ r, lab, change, canShare, selected }: { r: RepoInfo; lab: Lab; change: Change; canShare: boolean; selected?: string }) {
  const qc = useQueryClient();
  const writer = lab.permission !== "read";
  const integrationLab = workflowOf(lab) === "integration" && !!lab.integration;
  const history = useIntegrationHistory(r, integrationLab);
  const integratedAt = new Map(history.data?.history.filter((e) => e.source).map((e) => [e.source!.revision.id, e.version]) ?? []);
  const [conflict, setConflict] = useState<IntegrationConflict | undefined>();
  const [done, setDone] = useState("");
  const integrate = useIntegrate(r, {
    onSuccess: (res) => (setConflict(undefined), setDone(`Integrated as development v${res.integration.version}${res.replayed ? " (confirmed after a retry)" : ""}.`)),
    onConflict: (c) => (setDone(""), setConflict(c)),
  });
  const share = useMutation({
    mutationFn: (rev: string) => labApi.share(r.name, change.id, rev),
    onSettled: () => qc.invalidateQueries({ queryKey: k(r.name, "change", change.id) }),
  });
  const sharedSet = new Set(change.shared.map((s) => s.revision.id));
  return (
    <section aria-labelledby="revs-title">
      <div className="section-head">
        <h3 id="revs-title">{change.isOwner ? "Revisions" : "Shared revisions"}</h3>
        <span className="muted small">{change.isOwner ? "Every save is a durable revision. Only the ones you share are visible to others." : "Exact revisions the owner chose to share."}</span>
      </div>
      {change.revisions.length === 0 ? (
        <p className="muted small">No revisions to show.</p>
      ) : (
        <ul className="lab-list" aria-label={change.isOwner ? "Revisions" : "Shared revisions"}>
          {change.revisions.map((rv) => {
            const shared = sharedSet.has(rv.id.id) || rv.shared;
            return (
              <li key={rv.id.id} className={selected === rv.id.id ? "selected" : undefined}>
                <span className="lab-list-main">
                  <span className="row">
                    <RevId id={rv.id.id} />
                    <span className="tag">{rv.kind}</span>
                    {shared && <span className="tag lab-shared">shared</span>}
                    {change.head?.id === rv.id.id && <span className="tag">head</span>}
                    {integratedAt.has(rv.id.id) && <span className="tag lab-integrated">in development v{integratedAt.get(rv.id.id)}</span>}
                  </span>
                  <span className="muted small">
                    {rv.message || "No message"} · {rv.fileCount} file{rv.fileCount === 1 ? "" : "s"} · {ago(rv.createdAt)}
                  </span>
                </span>
                <span className="row">
                  <Link
                    className="button small"
                    to="/repos/$name/lab/changes/$change"
                    params={{ name: r.name, change: change.id }}
                    search={{ rev: rv.id.id }}
                    aria-label={`View files of ${rv.id.id}`}
                  >
                    View files
                  </Link>
                  {canShare && !shared && (
                    <button className="small" onClick={() => share.mutate(rv.id.id)} disabled={share.isPending} aria-label={`Share revision ${rv.id.id}`}>
                      Share this revision
                    </button>
                  )}
                  {integrationLab &&
                    writer &&
                    INTEGRABLE.has(rv.kind) &&
                    (change.isOwner ? change.head?.id !== rv.id.id : shared) &&
                    !integratedAt.has(rv.id.id) && (
                      <button className="small" onClick={() => integrate.mutate(rv.id.id)} disabled={integrate.isPending} aria-label={`Integrate revision ${rv.id.id} into development`}>
                        Integrate
                      </button>
                    )}
                </span>
              </li>
            );
          })}
        </ul>
      )}
      <Refusal error={share.error} />
      {done && (
        <p className="ok-text small" role="status">
          {done}
        </p>
      )}
      {!conflict && reasonOf(integrate.error) !== "integration_conflict" && <Refusal error={integrate.error} />}
      {conflict && (
        <IntegrationConflictView r={r} conflict={conflict} note={change.isOwner ? "To resolve, integrate your current head from the workspace above; it shows the choices." : "Only the change's owner can resolve this, by rebasing their workspace."} />
      )}
    </section>
  );
}

// ---- Owner workspace: editor with autosave ----

function useAutosave(r: RepoInfo, change: Change, identity: string) {
  const qc = useQueryClient();
  const [a] = useState(
    () =>
      new Autosave({
        head: change.head!.id,
        newKey,
        alive: () => stillShowing(identity),
        send: (body) => labApi.save(r.name, change.id, body),
        onSaved: (res, sent, prev) => seed(qc, r.name, res, sent, prev),
      }),
  );
  useEffect(() => () => a.dispose(), [a]);
  const snap = useSyncExternalStore(a.subscribe, a.getSnapshot);
  return [a, snap] as const;
}

// After a save, the new head's manifest and files are already known here: seed them so the
// editor doesn't flash while the server copies are read, then refresh from the server.
function seed(qc: QueryClient, repo: string, res: SaveResult, sent: ReadonlyMap<string, Draft>, prev: string) {
  const head = res.revision.id.id;
  const revision = res.revision.id;
  const old = qc.getQueryData<Manifest>(k(repo, "manifest", prev));
  if (old) {
    const entries = new Map(old.entries.map((e) => [e.path, e]));
    for (const [path, d] of sent) {
      if (d.op === "delete") entries.delete(path);
      else entries.set(path, { path, mode: d.mode, size: d.content !== undefined ? new TextEncoder().encode(d.content).length : (entries.get(path)?.size ?? 0), sha256: "" });
    }
    qc.setQueryData<Manifest>(k(repo, "manifest", head), { revision, manifestHash: res.revision.manifestHash, entries: [...entries.values()].sort((a, b) => (a.path < b.path ? -1 : 1)) });
    void qc.invalidateQueries({ queryKey: k(repo, "manifest", head) });
  }
  for (const [key, data] of qc.getQueriesData<LabFile>({ queryKey: k(repo, "file", prev) })) {
    const path = key[4] as string;
    if (data && !sent.has(path)) qc.setQueryData(k(repo, "file", head, path), { ...data, revision });
  }
  for (const [path, d] of sent)
    if (d.op === "put" && d.content !== undefined)
      qc.setQueryData<LabFile>(k(repo, "file", head, path), { revision, path, mode: d.mode, size: new TextEncoder().encode(d.content).length, sha256: "", encoding: "utf8", content: d.content });
  qc.setQueryData(k(repo, "change", res.change.id), res.change);
  void qc.invalidateQueries({ queryKey: k(repo, "changes") });
}

function stateText(s: SaveState, snap: Snapshot) {
  switch (s.kind) {
    case "saved":
      return snap.lastSaved ? `All changes saved · ${shortRev(snap.head)}${snap.lastSaved.replayed ? " (confirmed after a retry)" : ""}` : `Saved · ${shortRev(snap.head)}`;
    case "unsent":
      return snap.inflight.size ? "Saving… more edits waiting" : "Unsaved edits · saving shortly";
    case "saving":
      return snap.pending.size ? "Saving… more edits waiting" : s.attempt > 1 ? `Saving… (attempt ${s.attempt})` : "Saving…";
    case "retrying":
      return s.auto ? `Couldn't save (${s.message}); retrying the same save` : `Couldn't save (${s.message}). Your edits are kept here; use Save now to retry.`;
    case "blocked":
      return "Not saved: autosave stopped for this draft";
  }
}

function OwnerWorkspace({ r, lab, change, identity }: { r: RepoInfo; lab: Lab; change: Change; identity: string }) {
  const [a, snap] = useAutosave(r, change, identity);
  const head = snap.head;
  const manifest = useQuery({ queryKey: k(r.name, "manifest", head), queryFn: () => labApi.manifest(r.name, head), placeholderData: keepPreviousData, staleTime: Infinity });
  const [selected, setSelected] = useState<string | undefined>();
  const dirty = snap.pending.size > 0 || snap.inflight.size > 0;
  const qc = useQueryClient();
  const navigate = useNavigate();
  useBlocker({
    shouldBlockFn: () => dirty && !window.confirm("Some edits in this workspace aren't saved yet. Leave anyway and lose them?"),
    enableBeforeUnload: () => dirty,
  });
  // Paths shown: the head's files, plus new files and minus deletions in the draft.
  const files = useMemo(() => {
    const m = new Map((manifest.data?.entries ?? []).map((e) => [e.path, { path: e.path, mode: e.mode as FileMode, size: e.size, state: "" as "" | "edited" | "new" | "deleted" }]));
    for (const drafts of [snap.inflight, snap.pending])
      for (const [path, d] of drafts) {
        const had = m.get(path);
        if (d.op === "delete") {
          if (had) had.state = "deleted";
        } else m.set(path, { path, mode: d.mode, size: d.content?.length ?? had?.size ?? 0, state: had && had.state !== "new" ? "edited" : had ? had.state : "new" });
      }
    return [...m.values()].sort((x, y) => (x.path < y.path ? -1 : 1));
  }, [manifest.data, snap.inflight, snap.pending]);
  const current = selected && files.some((f) => f.path === selected) ? selected : undefined;
  const serverHead = change.head?.id;
  const movedElsewhere = !!serverHead && serverHead !== head && snap.state.kind !== "saving" && !snap.inflight.size;
  const sharedHead = change.shared.some((s) => s.revision.id === head);
  const share = useMutation({
    mutationFn: () => labApi.share(r.name, change.id, head),
    onSettled: () => qc.invalidateQueries({ queryKey: k(r.name, "change", change.id) }),
  });
  return (
    <section className="lab-workspace" aria-labelledby="ws-title">
      <div className="section-head">
        <h3 id="ws-title">Workspace</h3>
        <span className="muted small">Edits autosave after a brief pause as private revisions.</span>
      </div>
      <SaveBar a={a} snap={snap} />
      {workflowOf(lab) === "integration" && lab.integration && <IntegratePanel r={r} lab={lab} head={lab.integration} change={change} a={a} snap={snap} busy={dirty || snap.state.kind === "blocked" || movedElsewhere} />}
      <div className="lab-sharebar">
        <span className="small">
          Head <RevId id={head} label="head revision" />
          {sharedHead ? <span className="tag lab-shared">shared</span> : <span className="tag">private</span>}
        </span>
        <button
          onClick={() => share.mutate()}
          disabled={share.isPending || dirty || sharedHead || movedElsewhere}
          aria-describedby="share-help"
        >
          {share.isPending ? "Sharing…" : `Share this revision (${shortRev(head)})`}
        </button>
        <span id="share-help" className="muted small">
          {dirty ? "Wait for your edits to save; only saved revisions can be shared." : sharedHead ? "Others can see this exact revision. Later saves stay private." : "Shares exactly this revision; later saves stay private until shared."}
        </span>
        <Refusal error={share.error} />
      </div>
      {movedElsewhere && snap.state.kind !== "blocked" && (
        <p className="warn small" role="status">
          This workspace was saved from somewhere else (another tab or the CLI) since this page loaded: the server's head is <code>{shortRev(serverHead!)}</code>. Your next save will be refused
          until you choose how to continue.
          {!dirty && (
            <button className="small" onClick={() => a.moveTo(serverHead!)}>
              Continue from {shortRev(serverHead!)}
            </button>
          )}
        </p>
      )}
      {snap.state.kind === "blocked" && <Recovery r={r} a={a} snap={snap} state={snap.state} serverHead={serverHead} />}
      <div className="lab-editor">
        <div className="lab-files">
          <FileList files={files} selected={current} onSelect={setSelected} loading={manifest.isPending} />
          <NewFile
            disabled={manifest.isPlaceholderData || manifest.isPending}
            exists={(p) => files.some((f) => f.path === p && f.state !== "deleted")}
            onCreate={(path, mode) => {
              a.edit(path, { op: "put", mode, content: "" });
              setSelected(path);
            }}
          />
        </div>
        <div className="lab-pane">
          {current ? (
            <Editor key={current} r={r} a={a} snap={snap} path={current} entry={files.find((f) => f.path === current)!} listStale={manifest.isPlaceholderData} />
          ) : (
            <div className="empty-card">
              <strong>{files.length ? "Choose a file to edit" : "This workspace has no files yet"}</strong>
              <span>Create a file to start; it saves as soon as you pause typing.</span>
            </div>
          )}
        </div>
      </div>
      <Adopt r={r} change={change} a={a} snap={snap} onAdopted={(id) => navigate({ to: "/repos/$name/lab/changes/$change", params: { name: r.name, change: change.id }, search: { rev: id } })} />
    </section>
  );
}

function SaveBar({ a, snap }: { a: Autosave; snap: Snapshot }) {
  const s = snap.state;
  const tone = s.kind === "saved" ? "ok" : s.kind === "blocked" || (s.kind === "retrying" && !s.auto) ? "bad" : s.kind === "retrying" ? "warn" : "busy";
  const canFlush = s.kind === "unsent" || s.kind === "retrying" || (s.kind === "saving" && snap.pending.size > 0);
  return (
    <div className={`lab-savebar lab-${tone}`}>
      <span role="status" aria-live="polite" className="lab-savestate" data-state={s.kind}>
        {(s.kind === "saving" || s.kind === "unsent") && <span className="spinner" aria-hidden />}
        {stateText(s, snap)}
      </span>
      <span className="spacer" />
      {(snap.pending.size > 0 || snap.inflight.size > 0) && (
        <span className="muted small">
          {snap.inflight.size > 0 && `${snap.inflight.size} file${snap.inflight.size === 1 ? "" : "s"} sending`}
          {snap.inflight.size > 0 && snap.pending.size > 0 && " · "}
          {snap.pending.size > 0 && `${snap.pending.size} file${snap.pending.size === 1 ? "" : "s"} waiting`}
        </span>
      )}
      <button className="small" onClick={() => a.flush()} disabled={!canFlush}>
        Save now
      </button>
    </div>
  );
}

// What to do after the server refused a save. Every unsent edit stays in this page.
function Recovery({ r, a, snap, state, serverHead }: { r: RepoInfo; a: Autosave; snap: Snapshot; state: Extract<SaveState, { kind: "blocked" }>; serverHead?: string }) {
  const qc = useQueryClient();
  const [compare, setCompare] = useState(false);
  const paths = [...snap.pending.keys()];
  const current = (state.data.currentHead as { id?: string } | undefined)?.id ?? serverHead;
  const refused = [state.data.path, ...(((state.data.paths as string[] | undefined) ?? []))].filter((p): p is string => typeof p === "string");
  let body: ReactNode;
  if (state.reason === "stale_head") {
    body = (
      <>
        <p>
          <strong>This workspace moved since this page saved.</strong> Another tab or the CLI saved revision <code>{current ? shortRev(current) : "?"}</code>. Your edits to {paths.length} file
          {paths.length === 1 ? "" : "s"} are kept here and weren't sent. Nothing was overwritten.
        </p>
        <div className="row">
          <button onClick={() => setCompare(!compare)} aria-expanded={compare}>
            {compare ? "Hide comparison" : "Compare with the latest revision"}
          </button>
          {current && (
            <button className="primary" onClick={() => a.saveOnto(current)}>
              Save my edits on top of {shortRev(current)}
            </button>
          )}
          <DiscardAll a={a} />
        </div>
        {compare && current && <Compare r={r} head={current} snap={snap} />}
      </>
    );
  } else if (["invalid_path", "path_collision", "unsupported_mode", "too_large", "invalid_input"].includes(state.reason)) {
    body = (
      <>
        <p>
          <strong>The server refused this save:</strong> {state.message}
          {refused.length > 0 && (
            <>
              {" "}
              (<code>{refused.join(", ")}</code>)
            </>
          )}
          . Your edits are kept. Remove or fix the refused file, then resume autosave.
        </p>
        <ul className="lab-conflicts" aria-label="Unsaved files">
          {paths.map((p) => (
            <li key={p}>
              <code>{p}</code>
              <button className="small" onClick={() => a.discard(p)}>
                Remove {p} from my draft
              </button>
            </li>
          ))}
        </ul>
        <div className="row">
          <button className="primary" onClick={() => a.resume()}>
            Resume autosave
          </button>
          <DiscardAll a={a} />
        </div>
      </>
    );
  } else {
    body = (
      <>
        <p>
          <strong>Saving stopped:</strong> {state.reason === "identity_changed" ? state.message : explain(new ApiError(state.status, state.message, state.data))} Your text stays on this
          page until you leave it; copy anything you need.
        </p>
        <div className="row">
          <button onClick={() => qc.invalidateQueries({ queryKey: k(r.name) })}>Check again</button>
          {state.reason !== "identity_changed" && <button onClick={() => a.resume()}>Try saving again</button>}
        </div>
      </>
    );
  }
  return (
    <div className="lab-recovery" role="alert">
      {body}
      <code className="reason">{state.reason}</code>
    </div>
  );
}

function DiscardAll({ a }: { a: Autosave }) {
  const [sure, setSure] = useState(false);
  return sure ? (
    <span className="row">
      <span className="small">Discard every unsent edit?</span>
      <button className="danger small" onClick={() => a.discardAll()}>
        Discard them
      </button>
      <button className="small" onClick={() => setSure(false)}>
        Keep them
      </button>
    </span>
  ) : (
    <button onClick={() => setSure(true)}>Discard my unsent edits…</button>
  );
}

// Side by side: each unsent file as it is now on the server's latest head, and my draft.
function Compare({ r, head, snap }: { r: RepoInfo; head: string; snap: Snapshot }) {
  return (
    <div className="lab-compare">
      {[...snap.pending].map(([path, d]) => (
        <ComparePath key={path} r={r} head={head} path={path} draft={d} />
      ))}
    </div>
  );
}

function ComparePath({ r, head, path, draft }: { r: RepoInfo; head: string; path: string; draft: Draft }) {
  const latest = useQuery({ queryKey: k(r.name, "file", head, path), queryFn: () => labApi.file(r.name, head, path), staleTime: Infinity, retry: false });
  const missing = reasonOf(latest.error) === "path_not_found" || reasonOf(latest.error) === "not_found";
  const theirs = latest.data ? (latest.data.encoding === "utf8" ? latest.data.content : "(binary file)") : missing ? "(not in the latest revision)" : "";
  const mine = draft.op === "delete" ? "(deleted in my draft)" : (draft.content ?? "(binary content)");
  return (
    <div className="lab-pair">
      <h4>
        <code>{path}</code>
      </h4>
      <div className="lab-pair-cols">
        <figure>
          <figcaption>Latest revision {shortRev(head)}</figcaption>
          {latest.isPending ? <span className="spinner" aria-label="Loading" /> : <pre className="lab-pre">{theirs}</pre>}
        </figure>
        <figure>
          <figcaption>My unsent draft</figcaption>
          <pre className="lab-pre">{mine}</pre>
        </figure>
      </div>
    </div>
  );
}

type FileRow = { path: string; mode: FileMode; size: number; state: "" | "edited" | "new" | "deleted" };

// Each file button is named by its path alone (stable while a draft comes and goes); its
// executable and unsaved/new/deleted marks are its description.
function FileList({ files, selected, onSelect, loading }: { files: FileRow[]; selected?: string; onSelect: (p: string) => void; loading: boolean }) {
  const id = useId();
  if (loading) return <span className="spinner" aria-label="Loading files" />;
  if (!files.length) return <p className="muted small">No files yet.</p>;
  return (
    <ul className="lab-filelist" aria-label="Workspace files">
      {files.map((f, i) => {
        const marked = f.mode === "executable" || !!f.state;
        return (
          <li key={f.path}>
            <button
              className={f.path === selected ? "active" : undefined}
              aria-current={f.path === selected ? "true" : undefined}
              aria-label={f.path}
              aria-describedby={marked ? `${id}-${i}` : undefined}
              onClick={() => onSelect(f.path)}
            >
              <span className={`lab-path${f.state === "deleted" ? " lab-deleted" : ""}`}>{f.path}</span>
              {marked && (
                <span id={`${id}-${i}`} className="lab-file-marks">
                  {f.mode === "executable" && <span className="tag">exec</span>}
                  {f.state && <span className={`tag lab-${f.state}`}>{f.state === "edited" ? "unsaved" : f.state}</span>}
                </span>
              )}
            </button>
          </li>
        );
      })}
    </ul>
  );
}

// disabled: the head's file list is still loading (a path could already exist there).
function NewFile({ exists, onCreate, disabled }: { exists: (p: string) => boolean; onCreate: (path: string, mode: FileMode) => void; disabled?: boolean }) {
  const [path, setPath] = useState("");
  const [exec, setExec] = useState(false);
  const id = useId();
  const clean = path.trim();
  const problem = !clean ? "" : clean.startsWith("/") || clean.endsWith("/") ? "Use a relative path without a leading or trailing /." : exists(clean) ? "That file already exists." : "";
  return (
    <form
      className="lab-newfile"
      aria-label="New file"
      onSubmit={(e) => {
        e.preventDefault();
        if (!clean || problem || disabled) return;
        onCreate(clean, exec ? "executable" : "file");
        setPath("");
        setExec(false);
      }}
    >
      <label htmlFor={`${id}-p`} className="repo-form-label">
        New file path
      </label>
      <input id={`${id}-p`} value={path} onChange={(e) => setPath(e.target.value)} placeholder="docs/notes.md" aria-invalid={!!problem} aria-describedby={`${id}-e`} />
      <label className="check">
        <input type="checkbox" checked={exec} onChange={(e) => setExec(e.target.checked)} /> Executable
      </label>
      <button type="submit" className="small" disabled={!clean || !!problem || disabled}>
        Add file
      </button>
      <p id={`${id}-e`} className="field-error" role={problem ? "alert" : undefined}>
        {problem}
      </p>
    </form>
  );
}

// Edits are always made to the content of the head they will be saved against. Without a
// draft, the source shown for editing must be this exact head's file: never another
// revision's copy kept on screen while the head's own copy loads (typing into that would
// save the older content as the newest revision, with no refusal).
function Editor({ r, a, snap, path, entry, listStale }: { r: RepoInfo; a: Autosave; snap: Snapshot; path: string; entry: FileRow; listStale: boolean }) {
  const draft = snap.pending.get(path) ?? snap.inflight.get(path);
  const inHead = entry.state !== "new";
  const file = useQuery({
    queryKey: k(r.name, "file", snap.head, path),
    queryFn: () => labApi.file(r.name, snap.head, path),
    enabled: inHead && !(draft?.op === "put" && draft.content !== undefined),
    staleTime: Infinity,
  });
  const id = useId();
  const current = file.data && file.data.revision.id === snap.head ? file.data : undefined;
  const deleted = draft?.op === "delete";
  const binary = draft ? draft.op === "put" && draft.contentBase64 !== undefined : current?.encoding === "base64";
  const text = draft?.op === "put" ? draft.content : current?.encoding === "utf8" ? current.content : undefined;
  // What the controls act on is known: a draft, or this head's own file.
  const ready = !!draft || !!current;
  const mode: FileMode = draft?.op === "put" ? draft.mode : (current?.mode ?? entry.mode);
  const loading = !ready && !file.error;
  const putMode = (m: FileMode) => {
    if (draft?.op === "put" && draft.contentBase64 !== undefined) a.edit(path, { op: "put", mode: m, contentBase64: draft.contentBase64 });
    else if (text !== undefined) a.edit(path, { op: "put", mode: m, content: text });
    else if (current?.encoding === "base64") a.edit(path, { op: "put", mode: m, contentBase64: current.content });
  };
  return (
    <div className="file-box lab-filebox">
      <div className="file-head">
        <h4 className="file-title">
          <strong>{path}</strong>
        </h4>
        <label className="check">
          <input type="checkbox" checked={mode === "executable"} disabled={deleted || !ready} onChange={(e) => putMode(e.target.checked ? "executable" : "file")} /> Executable
        </label>
        <span className="spacer" />
        {deleted ? (
          inHead ? (
            <button className="small" onClick={() => a.discard(path)} disabled={!snap.pending.has(path)}>
              Undo delete
            </button>
          ) : null
        ) : (
          <button
            className="small danger"
            onClick={() => (inHead ? a.edit(path, { op: "delete" }) : a.discard(path))}
            disabled={inHead ? !ready || listStale : !snap.pending.has(path)}
          >
            Delete file
          </button>
        )}
      </div>
      {deleted ? (
        <p className="file-note">This file is deleted in your draft.</p>
      ) : file.error && !draft ? (
        <LoadError what="this file" error={file.error} retry={() => file.refetch()} busy={file.isFetching} />
      ) : binary ? (
        <div className="file-note">
          <span>Binary file{current ? ` (${bytes(current.size)})` : ""}; it can't be edited here.</span>
          <a className="button small" href={labApi.rawUrl(r.name, snap.head, path)} download>
            Download
          </a>
        </div>
      ) : loading ? (
        <div className="file-note" aria-busy="true">
          <span className="spinner" aria-label={`Loading ${path} at ${shortRev(snap.head)}`} />
          <span className="small">Loading this file at {shortRev(snap.head)} before it can be edited…</span>
        </div>
      ) : (
        <>
          <label htmlFor={`${id}-ed`} className="sr-only">
            Contents of {path}
          </label>
          <textarea
            id={`${id}-ed`}
            className="lab-code lab-text"
            spellCheck={false}
            value={text ?? ""}
            onChange={(e) => a.edit(path, { op: "put", mode, content: e.target.value })}
            onKeyDown={(e) => {
              if ((e.metaKey || e.ctrlKey) && e.key === "s") {
                e.preventDefault();
                a.flush();
              }
            }}
          />
        </>
      )}
    </div>
  );
}

// Adopt another change's exact shared revision into this workspace. The person picks the
// revision; a conflict saves nothing and shows both versions.
function Adopt({ r, change, a, snap, onAdopted }: { r: RepoInfo; change: Change; a: Autosave; snap: Snapshot; onAdopted: (rev: string) => void }) {
  const qc = useQueryClient();
  const changes = useQuery({ queryKey: k(r.name, "changes"), queryFn: () => labApi.changes(r.name), refetchInterval: POLL });
  const others = (changes.data?.changes ?? []).filter((c) => c.id !== change.id && c.shared.length > 0);
  const [rev, setRev] = useState("");
  const keyFor = useRef<{ sig: string; key: string } | undefined>(undefined);
  const dirty = snap.pending.size > 0 || snap.inflight.size > 0 || snap.state.kind === "blocked";
  const adopt = useMutation({
    mutationFn: () => {
      const sig = `${rev}@${snap.head}`;
      if (keyFor.current?.sig !== sig) keyFor.current = { sig, key: newKey() };
      return labApi.adopt(r.name, change.id, { revision: rev, expectedHead: snap.head, idempotencyKey: keyFor.current.key });
    },
    onSuccess: (res) => {
      a.moveTo(res.revision.id.id);
      qc.setQueryData(k(r.name, "change", change.id), res.change);
      onAdopted(res.revision.id.id);
    },
  });
  const conflicts = (adopt.error instanceof ApiError ? (adopt.error.data.conflicts as Conflict[] | undefined) : undefined) ?? [];
  const id = useId();
  if (!others.length) return null;
  return (
    <form
      className="inline-panel lab-form lab-adopt"
      aria-label="Adopt a shared revision"
      onSubmit={(e) => {
        e.preventDefault();
        if (rev && !dirty) adopt.mutate();
      }}
    >
      <strong>Adopt a shared revision</strong>
      <p className="muted small">Bring another change's exact shared revision into your workspace as a new private revision. It records the dependency.</p>
      <div className="lab-field">
        <label htmlFor={`${id}-rev`}>Shared revision to adopt</label>
        <select id={`${id}-rev`} value={rev} onChange={(e) => (setRev(e.target.value), adopt.reset())}>
          <option value="">Choose a revision…</option>
          {others.map((c) => (
            <optgroup key={c.id} label={`${c.title} (${c.isOwner ? "you" : c.owner.name})`}>
              {c.shared.map((s) => (
                <option key={s.revision.id} value={s.revision.id}>
                  {shortRev(s.revision.id)} · shared {ago(s.sharedAt)}
                </option>
              ))}
            </optgroup>
          ))}
        </select>
      </div>
      <div className="row">
        <button type="submit" disabled={!rev || dirty || adopt.isPending}>
          {adopt.isPending ? "Adopting…" : rev ? `Adopt ${shortRev(rev)}` : "Adopt"}
        </button>
        {dirty && <span className="muted small">Wait until your edits are saved.</span>}
      </div>
      <Refusal error={adopt.error} />
      {conflicts.length > 0 && (
        <div className="lab-conflict-detail" aria-label="Conflicting files" role="group">
          <p className="small">
            Both saved versions are kept. A conflicting file adopts cleanly once your version equals theirs (or the original): copy theirs into your draft and edit after adopting, or keep yours and
            skip adopting.
          </p>
          {conflicts.map((c) => (
            <AdoptConflict key={c.path} r={r} c={c} head={snap.head} theirs={rev} a={a} />
          ))}
        </div>
      )}
    </form>
  );
}

function AdoptConflict({ r, c, head, theirs, a }: { r: RepoInfo; c: Conflict; head: string; theirs: string; a: Autosave }) {
  const fetchOpt = (rev: string) => ({ queryKey: k(r.name, "file", rev, c.path), queryFn: () => labApi.file(r.name, rev, c.path), staleTime: Infinity, retry: false });
  const mine = useQuery(fetchOpt(head));
  const other = useQuery(fetchOpt(theirs));
  const show = (q: typeof mine) => (q.isPending ? "Loading…" : q.data ? (q.data.encoding === "utf8" ? q.data.content : "(binary file)") : "(absent)");
  return (
    <div className="lab-pair">
      <h4>
        <code>{c.path}</code> · {conflictKind(c.kind)}
      </h4>
      <div className="lab-pair-cols">
        <figure>
          <figcaption>Your saved version ({shortRev(head)})</figcaption>
          <pre className="lab-pre">{show(mine)}</pre>
        </figure>
        <figure>
          <figcaption>Their shared version ({shortRev(theirs)})</figcaption>
          <pre className="lab-pre">{show(other)}</pre>
        </figure>
      </div>
      <div className="row">
        {other.data?.encoding === "utf8" ? (
          <button type="button" className="small" onClick={() => a.edit(c.path, { op: "put", mode: other.data!.mode, content: other.data!.content })}>
            Copy their version into my draft
          </button>
        ) : (
          !other.data && !other.isPending && (
            <button type="button" className="small" onClick={() => a.edit(c.path, { op: "delete" })}>
              Delete it in my draft too
            </button>
          )
        )}
      </div>
    </div>
  );
}

// ---- Read-only revision browser (any visible revision) ----

function RevisionBrowser({ r, change, rev, file }: { r: RepoInfo; change: Change; rev: string; file?: string }) {
  const manifest = useQuery({ queryKey: k(r.name, "manifest", rev), queryFn: () => labApi.manifest(r.name, rev), staleTime: Infinity });
  const diff = useQuery({ queryKey: k(r.name, "diff", rev, change.base.revision.id), queryFn: () => labApi.diff(r.name, rev, change.base.revision.id), staleTime: Infinity });
  const heading = useRef<HTMLHeadingElement>(null);
  useEffect(() => heading.current?.focus(), [rev]);
  const status = new Map(diff.data?.files.map((f) => [f.path, f.status]) ?? []);
  return (
    <section className="lab-browser" aria-labelledby="browse-title">
      <div className="section-head">
        <h3 id="browse-title" tabIndex={-1} ref={heading}>
          Files at <code>{shortRev(rev)}</code>
        </h3>
        <span className="muted small">Read-only. Changes are shown against the change's base ({shortRev(change.base.revision.id)}).</span>
        <span className="spacer" />
        <Link className="small" to="/repos/$name/lab/changes/$change" params={{ name: r.name, change: change.id }} search={{}}>
          Close
        </Link>
      </div>
      {manifest.isPending && <span className="spinner" aria-label="Loading files" />}
      {manifest.error && <LoadError what="this revision" error={manifest.error} retry={() => manifest.refetch()} busy={manifest.isFetching} />}
      {manifest.data && (
        <div className="lab-editor">
          <ul className="lab-filelist" aria-label={`Files at ${rev}`}>
            {[...manifest.data.entries.map((e) => e.path), ...(diff.data?.files.filter((f) => f.status === "deleted").map((f) => f.path) ?? [])].sort().map((p) => (
              <li key={p}>
                <Link
                  to="/repos/$name/lab/changes/$change"
                  params={{ name: r.name, change: change.id }}
                  search={{ rev, file: p }}
                  className={p === file ? "active" : undefined}
                  aria-current={p === file ? "true" : undefined}
                >
                  <span className={`lab-path${status.get(p) === "deleted" ? " lab-deleted" : ""}`}>{p}</span>
                  {status.get(p) && <span className={`tag lab-${status.get(p)}`}>{status.get(p)}</span>}
                </Link>
              </li>
            ))}
          </ul>
          <div className="lab-pane">{file ? <FileDiff r={r} from={change.base.revision.id} to={rev} path={file} /> : <p className="muted small">Choose a file.</p>}</div>
        </div>
      )}
    </section>
  );
}

function FileDiff({ r, from, to, path }: { r: RepoInfo; from: string; to: string; path: string }) {
  const opt = (rev: string) => ({ queryKey: k(r.name, "file", rev, path), queryFn: () => labApi.file(r.name, rev, path), staleTime: Infinity, retry: false });
  const before = useQuery(opt(from));
  const after = useQuery(opt(to));
  const absent = (q: typeof before) => !!q.error && ["path_not_found", "not_found"].includes(reasonOf(q.error) ?? "");
  if ((before.isPending && !absent(before)) || (after.isPending && !absent(after))) return <span className="spinner" aria-label="Loading file" />;
  if (before.error && !absent(before)) return <LoadError what="the earlier file" error={before.error} retry={() => before.refetch()} busy={before.isFetching} />;
  if (after.error && !absent(after)) return <LoadError what="this file" error={after.error} retry={() => after.refetch()} busy={after.isFetching} />;
  const binary = before.data?.encoding === "base64" || after.data?.encoding === "base64";
  return (
    <div className="file-box">
      <div className="file-head">
        <h4 className="file-title">
          <strong>{path}</strong>
        </h4>
        {after.data && <span>{bytes(after.data.size)}</span>}
        {after.data?.mode === "executable" && <span className="tag">executable</span>}
        <span className="spacer" />
        {after.data && (
          <a className="button small" href={labApi.rawUrl(r.name, to, path)} download>
            Download
          </a>
        )}
      </div>
      {binary ? <p className="file-note">Binary file; download it to inspect.</p> : <TextDiff before={before.data?.content ?? ""} after={after.data?.content ?? ""} label={`Changes to ${path}`} />}
    </div>
  );
}

function TextDiff({ before, after, label }: { before: string; after: string; label: string }) {
  const d = useMemo(() => lineDiff(before, after), [before, after]);
  return (
    <div className="code-view lab-diff" role="region" aria-label={label} tabIndex={0}>
      {d.approximate && <p className="file-note">Large change: shown as replaced lines.</p>}
      <table>
        <tbody>
          {d.lines.map((l, i) => (
            <tr key={i} className={l.k === "+" ? "lab-add" : l.k === "-" ? "lab-del" : undefined}>
              <td className="ln">{l.o ?? ""}</td>
              <td className="ln">{l.n ?? ""}</td>
              <td className="code">
                <span className="sr-only">{l.k === "+" ? "added: " : l.k === "-" ? "removed: " : ""}</span>
                {l.k === " " ? " " : l.k} {l.t}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

// ---- Candidate page ----

export function LabCandidatePage() {
  const { name, candidate } = useParams({ strict: false }) as { name: string; candidate: string };
  return (
    <RepoShell name={name} tab="lab">
      {(r) => <LabFrame r={r}>{(lab) => <CandidateView r={r} lab={lab} id={candidate} key={candidate} />}</LabFrame>}
    </RepoShell>
  );
}

function CandidateView({ r, lab, id }: { r: RepoInfo; lab: Lab; id: string }) {
  const qc = useQueryClient();
  const cand = useQuery({ queryKey: k(r.name, "candidate", id), queryFn: () => labApi.candidate(r.name, id), refetchInterval: POLL });
  const c = cand.data;
  const policy = useQuery({ queryKey: k(r.name, "policy", c?.policy.version), queryFn: () => labApi.policy(r.name, c!.policy.version), enabled: !!c, staleTime: Infinity });
  const search = useSearch({ strict: false }) as { file?: string };
  const writer = lab.permission !== "read";
  const admin = lab.permission === "admin";
  const validate = useMutation({
    mutationFn: () => labApi.validate(r.name, id),
    onSettled: () => {
      qc.invalidateQueries({ queryKey: k(r.name, "candidate", id) });
      qc.invalidateQueries({ queryKey: k(r.name, "candidates") });
    },
  });
  if (cand.isPending) return <span className="spinner" aria-label="Loading the candidate" />;
  const candError = blockingError(cand);
  if (candError || !c) return <LoadError what="this candidate" error={candError ?? new Error("unavailable")} retry={() => cand.refetch()} busy={cand.isFetching} />;
  const v = c.latestValidation;
  const results = new Map(v?.results.map((x) => [x.rule, x]) ?? []);
  return (
    <div className="lab">
      <LabHead r={r} lab={lab} title={<>Candidate {shortRev(c.id)}</>} sub={<span>Candidate</span>} />
      <RefreshFailed what="this candidate" q={cand} />
      <div className="row">
        <Status s={c.status} />
        <span className="muted small">
          Composed by {c.createdBy.name} {ago(c.createdAt)} · immutable: later saves and shares never change it.
        </span>
      </div>
      <dl className="lab-facts">
        <div>
          <dt>Base</dt>
          <dd>
            {baseLabel(c.base, lab.channel.name)} <RevId id={c.base.revision.id} label="base revision" />
          </dd>
        </div>
        <div>
          <dt>Candidate revision</dt>
          <dd>
            <RevId id={c.revision.id} label="candidate revision" />
          </dd>
        </div>
        <div>
          <dt>Content hash</dt>
          <dd>
            <code className="small" title={c.manifestHash}>
              {c.manifestHash.slice(0, 19)}…
            </code>
          </dd>
        </div>
        <div>
          <dt>Policy</dt>
          <dd>
            v{c.policy.version}{" "}
            <code className="small" title={c.policy.hash}>
              {c.policy.hash ? `${c.policy.hash.slice(0, 15)}…` : "(no rules)"}
            </code>
          </dd>
        </div>
      </dl>

      {c.integration && (
        <p className="small" role="note">
          Frozen from development <strong>v{c.integration.version}</strong> (<RevId id={c.integration.revision.id} label="development revision" />
          ). Later integrations don't change it.{" "}
          <Link to="/repos/$name/lab/integration" params={{ name: r.name }} search={{ rev: c.integration.revision.id }}>
            View that version
          </Link>
        </p>
      )}
      {c.inputs.length > 0 && <section aria-labelledby="inputs-title">
        <div className="section-head">
          <h3 id="inputs-title">Inputs</h3>
          <span className="muted small">The exact shared revisions combined, in order.</span>
        </div>
        <ul className="lab-list" aria-label="Inputs">
          {c.inputs.map((i) => (
            <li key={i.revision.id}>
              <span className="lab-list-main">
                <strong>{i.title}</strong>
                <span className="row">
                  <RevId id={i.revision.id} label="input revision" />
                </span>
              </span>
              <Link className="button small" to="/repos/$name/lab/changes/$change" params={{ name: r.name, change: i.change }} search={{ rev: i.revision.id }}>
                View this revision
              </Link>
            </li>
          ))}
        </ul>
      </section>}

      <section aria-labelledby="checks-title">
        <div className="section-head">
          <h3 id="checks-title">Configured checks</h3>
          <span className="muted small">A pass means only these declarative checks passed on these exact files: not a build, tests or proof of correctness.</span>
        </div>
        {policy.data && policy.data.rules.length === 0 && <p className="muted small">Policy v{c.policy.version} has no rules, so this candidate can't be validated. Compose a new candidate after an administrator sets checks.</p>}
        {policy.data && <RuleList rules={policy.data.rules} version={c.policy.version} results={results} />}
        {v && (
          <p className="small" role="status">
            Latest run: <span className={`lab-badge lab-${v.status}`}>{v.status}</span> by {v.runBy.name} {ago(v.completedAt)} · receipt <code title={v.receipt}>{v.receipt.slice(0, 15)}…</code>
          </p>
        )}
        {writer && c.status !== "promoted" && (
          <div className="row">
            <button onClick={() => validate.mutate()} disabled={validate.isPending || policy.data?.rules.length === 0}>
              {validate.isPending ? "Running checks…" : v ? "Run the configured checks again" : "Run the configured checks"}
            </button>
          </div>
        )}
        <Refusal error={validate.error} />
      </section>

      <CandidateFiles r={r} c={c} file={search.file} />
      <Promotion r={r} lab={lab} c={c} admin={admin} />
    </div>
  );
}

function CandidateFiles({ r, c, file }: { r: RepoInfo; c: Candidate; file?: string }) {
  const diff = useQuery({ queryKey: k(r.name, "diff", c.revision.id, c.base.revision.id), queryFn: () => labApi.diff(r.name, c.revision.id, c.base.revision.id), staleTime: Infinity });
  return (
    <section aria-labelledby="cfiles-title">
      <div className="section-head">
        <h3 id="cfiles-title">Changes from the base</h3>
      </div>
      {diff.isPending && <span className="spinner" aria-label="Loading changes" />}
      {diff.error && <LoadError what="the changes" error={diff.error} retry={() => diff.refetch()} busy={diff.isFetching} />}
      {diff.data && diff.data.files.length === 0 && <p className="muted small">Same content as the base.</p>}
      {!!diff.data?.files.length && (
        <div className="lab-editor">
          <ul className="lab-filelist" aria-label="Changed files">
            {diff.data.files.map((f) => (
              <li key={f.path}>
                <Link
                  to="/repos/$name/lab/candidates/$candidate"
                  params={{ name: r.name, candidate: c.id }}
                  search={{ file: f.path }}
                  className={f.path === file ? "active" : undefined}
                  aria-current={f.path === file ? "true" : undefined}
                >
                  <span className="lab-path">{f.path}</span>
                  <span className={`tag lab-${f.status}`}>{f.status}</span>
                </Link>
              </li>
            ))}
          </ul>
          <div className="lab-pane">{file ? <FileDiff r={r} from={c.base.revision.id} to={c.revision.id} path={file} /> : <p className="muted small">Choose a file to see its content.</p>}</div>
        </div>
      )}
    </section>
  );
}

function Promotion({ r, lab, c, admin }: { r: RepoInfo; lab: Lab; c: Candidate; admin: boolean }) {
  const qc = useQueryClient();
  const release = useQuery({ queryKey: k(r.name, "release", c.release), queryFn: () => labApi.releases(r.name).then((l) => l.find((x) => x.id === c.release) ?? null), enabled: !!c.release });
  const promote = useMutation({
    mutationFn: () => labApi.promote(r.name, c.id, lab.channel.version),
    onSettled: () => qc.invalidateQueries({ queryKey: k(r.name) }),
  });
  const staleChannel = c.base.channelVersion !== lab.channel.version;
  const stalePolicy = c.policy.version !== lab.policy.version;
  return (
    <section aria-labelledby="promote-title">
      <div className="section-head">
        <h3 id="promote-title">Promotion</h3>
        <span className="muted small">Moves the lab's release channel to this candidate and stores its source archive. Doesn't deploy anything or change Git branches.</span>
      </div>
      {c.status === "promoted" ? (
        release.data ? (
          <ReleaseSummary r={r} rel={release.data} current={lab.latestRelease?.id === release.data.id} />
        ) : (
          <p className="small">Promoted as {c.release ? shortRev(c.release) : "a release"}.</p>
        )
      ) : (
        <>
          <p className="small">
            Channel {lab.channel.name} is at v{lab.channel.version}
            {lab.latestRelease ? ` (release ${lab.latestRelease.number})` : " (no release yet)"}. Promoting makes it v{lab.channel.version + 1}.
          </p>
          {staleChannel && (
            <p className="warn small" role="note">
              This candidate was composed on v{c.base.channelVersion}, but the channel is now at v{lab.channel.version}: it can't be promoted. Compose a new candidate on the current version.
            </p>
          )}
          {!staleChannel && stalePolicy && (
            <p className="warn small" role="note">
              The configured checks are now policy v{lab.policy.version}; this candidate uses v{c.policy.version}. Compose a new candidate to use the current checks.
            </p>
          )}
          {admin ? (
            <button className="primary" onClick={() => promote.mutate()} disabled={promote.isPending || c.status !== "passed"}>
              {promote.isPending ? "Promoting…" : `Promote to ${lab.channel.name} v${lab.channel.version + 1}`}
            </button>
          ) : (
            <p className="muted small">Only a repository administrator can promote.</p>
          )}
          {admin && c.status !== "passed" && <p className="muted small">Promotion needs a passing run of the configured checks.</p>}
          <Refusal error={promote.error}>
            {["stale_channel", "policy_stale"].includes(reasonOf(promote.error) ?? "") && (
              <Link className="button small" to="/repos/$name/lab" params={{ name: r.name }}>
                Compose a new candidate
              </Link>
            )}
          </Refusal>
        </>
      )}
    </section>
  );
}

// ---- Development integration (v2) ----

function useIntegrationHistory(r: RepoInfo, enabled = true) {
  return useQuery({ queryKey: k(r.name, "integration"), queryFn: () => labApi.integration(r.name), enabled, refetchInterval: POLL });
}

// Refetch what an integration or rebase can change; immutable snapshots stay cached.
function refreshLab(qc: QueryClient, repo: string) {
  const immutable = new Set(["file", "manifest", "diff"]);
  return qc.invalidateQueries({ queryKey: k(repo), predicate: (q) => !immutable.has(q.queryKey[2] as string) });
}

const conflictOf = (e: unknown) => (reasonOf(e) === "integration_conflict" ? ((e as ApiError).data as unknown as IntegrationConflict) : undefined);

// Integrate one exact revision. One retry key per revision: a retry after a lost answer
// repeats the same request; the server's order decides which of several racing ones wins.
function useIntegrate(r: RepoInfo, on: { onSuccess?: (res: Awaited<ReturnType<typeof labApi.integrate>>) => void; onConflict?: (c: IntegrationConflict) => void }) {
  const qc = useQueryClient();
  const keyFor = useRef<{ rev: string; key: string } | undefined>(undefined);
  return useMutation({
    mutationFn: (rev: string) => {
      if (keyFor.current?.rev !== rev) keyFor.current = { rev, key: newKey() };
      return labApi.integrate(r.name, { revision: rev, idempotencyKey: keyFor.current.key });
    },
    onSuccess: on.onSuccess,
    onError: (e) => {
      const c = conflictOf(e);
      if (c) on.onConflict?.(c);
    },
    onSettled: () => refreshLab(qc, r.name),
  });
}

function IntegratePanel({ r, lab, head, change, a, snap, busy }: { r: RepoInfo; lab: Lab; head: IntegrationHead; change: Change; a: Autosave; snap: Snapshot; busy: boolean }) {
  const qc = useQueryClient();
  const history = useIntegrationHistory(r);
  const [conflict, setConflict] = useState<IntegrationConflict | undefined>();
  const [done, setDone] = useState("");
  const integrate = useIntegrate(r, {
    onSuccess: (res) => {
      setConflict(undefined);
      setDone(`Integrated ${shortRev(res.entry.source?.revision.id ?? snap.head)} as development v${res.integration.version}${res.sharedNow ? "; it is now shared" : ""}${res.replayed ? " (confirmed after a retry)" : ""}.`);
    },
    onConflict: (c) => (setDone(""), setConflict(c)),
  });
  const keyFor = useRef<{ sig: string; key: string } | undefined>(undefined);
  const rebase = useMutation({
    mutationFn: ({ target, resolutions }: { target: number; resolutions: Resolution[] }) => {
      const body = { expectedHead: snap.head, targetIntegrationVersion: target, resolutions };
      const sig = JSON.stringify(body);
      if (keyFor.current?.sig !== sig) keyFor.current = { sig, key: newKey() };
      return labApi.rebase(r.name, change.id, { ...body, idempotencyKey: keyFor.current.key });
    },
    onSuccess: (res, v) => {
      a.moveTo(res.revision.id.id);
      qc.setQueryData(k(r.name, "change", change.id), res.change);
      setConflict(undefined);
      setDone(`Rebased onto development v${v.target} as ${shortRev(res.revision.id.id)} (private, your earlier revisions are kept). Integrate it to publish.`);
    },
    onError: (e) => {
      const c = conflictOf(e);
      if (c) setConflict(c);
    },
    onSettled: () => refreshLab(qc, r.name),
  });
  const inDev = history.data?.history.find((e) => e.source?.revision.id === snap.head);
  const baseVersion = change.base.kind === "integration" ? change.base.integrationVersion : undefined;
  const behind = baseVersion !== undefined && baseVersion < head.version;
  const staleTarget = reasonOf(rebase.error) === "stale_integration" ? Number((rebase.error as ApiError).data.integrationVersion) : undefined;
  return (
    <section className="inline-panel lab-integrate" aria-labelledby="integrate-title">
      <div className="row">
        <strong id="integrate-title">Development (integration)</strong>
        <span className="muted small">
          Currently v{head.version}. Your change is based on {baseLabel(change.base, lab.channel.name)}.
        </span>
      </div>
      <p className="muted small">
        Adds this exact revision to shared development. Different files combine automatically; for a file someone else changed first, you choose what to keep. Not a validation or release.
      </p>
      <div className="row">
        <button className="primary" onClick={() => integrate.mutate(snap.head)} disabled={busy || integrate.isPending || rebase.isPending || !!inDev}>
          {integrate.isPending ? "Integrating…" : inDev ? `In development v${inDev.version}` : `Integrate ${shortRev(snap.head)} into development`}
        </button>
        {behind && (
          <button onClick={() => rebase.mutate({ target: head.version, resolutions: [] })} disabled={busy || rebase.isPending}>
            {rebase.isPending ? "Rebasing…" : `Rebase onto development v${head.version}`}
          </button>
        )}
        {busy && <span className="muted small">Wait until your edits are saved.</span>}
      </div>
      {done && (
        <p className="ok-text small" role="status">
          {done}
        </p>
      )}
      {!conflict && reasonOf(integrate.error) !== "integration_conflict" && <Refusal error={integrate.error} />}
      {reasonOf(rebase.error) !== "integration_conflict" && (
        <Refusal error={rebase.error}>
          {staleTarget !== undefined && !Number.isNaN(staleTarget) && (
            <button type="button" className="small" onClick={() => rebase.mutate({ target: staleTarget, resolutions: [] })}>
              Check against development v{staleTarget}
            </button>
          )}
        </Refusal>
      )}
      {conflict && (
        <IntegrationConflictView
          r={r}
          conflict={conflict}
          key={`${conflict.current.id}:${conflict.proposed.id}`}
          resolve={
            conflict.proposed.id === snap.head
              ? { pending: rebase.isPending, disabled: busy, onRebase: (resolutions) => rebase.mutate({ target: conflict.integrationVersion, resolutions }) }
              : undefined
          }
          note={conflict.proposed.id === snap.head ? undefined : "Your workspace changed since this comparison. Integrate again to compare your current head."}
        />
      )}
    </section>
  );
}

type Choice = Resolution["choice"];
const CHOICES: { value: Choice; label: string }[] = [
  { value: "current", label: "Keep development's version" },
  { value: "proposed", label: "Keep mine" },
  { value: "custom", label: "Write the combined version" },
  { value: "delete", label: "Delete the file" },
];

// The three versions of each conflicting file, and (for the owner) an explicit choice per
// file. Nothing is chosen in advance: no version wins without the person deciding.
function IntegrationConflictView({
  r,
  conflict,
  resolve,
  note,
}: {
  r: RepoInfo;
  conflict: IntegrationConflict;
  resolve?: { pending: boolean; disabled: boolean; onRebase: (res: Resolution[]) => void };
  note?: string;
}) {
  const [picks, setPicks] = useState<Record<string, { choice?: Choice; content?: string }>>({});
  const unresolved = new Set(conflict.unresolved ?? []);
  const ready = conflict.conflicts.every((c) => picks[c.path]?.choice && (picks[c.path].choice !== "custom" || picks[c.path].content !== undefined));
  return (
    <div className="lab-conflict-detail lab-integration-conflict" role="group" aria-label="Integration conflict">
      <p>
        <strong>
          {conflict.conflicts.length} file{conflict.conflicts.length === 1 ? "" : "s"} changed in development v{conflict.integrationVersion} since this revision's base.
        </strong>{" "}
        Development keeps the version accepted first. Nothing was integrated, and your revision is unchanged{resolve ? "; choose what to keep for each file, then rebase" : ""}.
      </p>
      {note && <p className="muted small">{note}</p>}
      {conflict.conflicts.map((c) => (
        <ConflictPath
          key={c.path}
          r={r}
          c={c}
          conflict={conflict}
          unresolved={unresolved.has(c.path)}
          pick={resolve ? picks[c.path] : undefined}
          onPick={resolve ? (p) => setPicks((cur) => ({ ...cur, [c.path]: { ...cur[c.path], ...p } })) : undefined}
        />
      ))}
      {resolve && (
        <div className="row">
          <button
            className="primary"
            disabled={!ready || resolve.pending || resolve.disabled}
            onClick={() =>
              resolve.onRebase(
                conflict.conflicts.map((c) => {
                  const p = picks[c.path];
                  return p.choice === "custom" ? { path: c.path, choice: "custom", content: p.content ?? "" } : { path: c.path, choice: p.choice! };
                }),
              )
            }
          >
            {resolve.pending ? "Rebasing…" : `Rebase onto development v${conflict.integrationVersion} with these choices`}
          </button>
          {!ready && <span className="muted small">Choose an option for every file.</span>}
        </div>
      )}
    </div>
  );
}

function ConflictPath({
  r,
  c,
  conflict,
  unresolved,
  pick,
  onPick,
}: {
  r: RepoInfo;
  c: Conflict;
  conflict: IntegrationConflict;
  unresolved: boolean;
  pick?: { choice?: Choice; content?: string };
  onPick?: (p: { choice?: Choice; content?: string }) => void;
}) {
  const opt = (rev: string) => ({ queryKey: k(r.name, "file", rev, c.path), queryFn: () => labApi.file(r.name, rev, c.path), staleTime: Infinity, retry: false });
  const base = useQuery(opt(conflict.base.id));
  const current = useQuery(opt(conflict.current.id));
  const mine = useQuery(opt(conflict.proposed.id));
  const text = (q: typeof base) => (q.isPending ? undefined : q.data ? (q.data.encoding === "utf8" ? q.data.content : null) : "");
  const show = (q: typeof base) => (q.isPending ? "Loading…" : q.data ? (q.data.encoding === "utf8" ? q.data.content : "(binary file)") : "(absent)");
  const id = useId();
  const binary = text(current) === null || text(mine) === null;
  return (
    <div className="lab-pair">
      <h4>
        <code>{c.path}</code> · {conflictKind(c.kind)}
        {unresolved && <span className="tag lab-deleted">needs a choice</span>}
      </h4>
      <div className="lab-three">
        <figure>
          <figcaption>Base ({shortRev(conflict.base.id)}): where this revision started</figcaption>
          <pre className="lab-pre">{show(base)}</pre>
        </figure>
        <figure>
          <figcaption>Development v{conflict.integrationVersion} ({shortRev(conflict.current.id)}): accepted first</figcaption>
          <pre className="lab-pre">{show(current)}</pre>
        </figure>
        <figure>
          <figcaption>Yours ({shortRev(conflict.proposed.id)})</figcaption>
          <pre className="lab-pre">{show(mine)}</pre>
        </figure>
      </div>
      {onPick && (
        <fieldset className="lab-choice">
          <legend className="small">What should {c.path} contain after the rebase?</legend>
          {CHOICES.filter((o) => !(o.value === "custom" && binary)).map((o) => (
            <label key={o.value} className="check">
              <input
                type="radio"
                name={`${id}-choice`}
                checked={pick?.choice === o.value}
                onChange={() => onPick({ choice: o.value, ...(o.value === "custom" && pick?.content === undefined ? { content: text(mine) ?? text(current) ?? "" } : {}) })}
              />{" "}
              {o.label}
            </label>
          ))}
          {pick?.choice === "custom" && (
            <div className="lab-field">
              <label htmlFor={`${id}-custom`}>Combined version of {c.path}</label>
              <div className="row">
                <button type="button" className="small" onClick={() => onPick({ content: text(current) ?? "" })}>
                  Start from development's
                </button>
                <button type="button" className="small" onClick={() => onPick({ content: text(mine) ?? "" })}>
                  Start from mine
                </button>
              </div>
              <textarea id={`${id}-custom`} className="lab-code" rows={8} spellCheck={false} value={pick.content ?? ""} onChange={(e) => onPick({ content: e.target.value })} />
            </div>
          )}
        </fieldset>
      )}
    </div>
  );
}

function FreezeButton({ r, lab, version }: { r: RepoInfo; lab: Lab; version: number }) {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const keyFor = useRef<{ sig: string; key: string } | undefined>(undefined);
  const freeze = useMutation({
    mutationFn: () => {
      const sig = `${lab.channel.version}:${version}`;
      if (keyFor.current?.sig !== sig) keyFor.current = { sig, key: newKey() };
      return labApi.createCandidate(r.name, { baseChannelVersion: lab.channel.version, integrationVersion: version, idempotencyKey: keyFor.current.key });
    },
    onSuccess: (c) => {
      qc.invalidateQueries({ queryKey: k(r.name, "candidates") });
      navigate({ to: "/repos/$name/lab/candidates/$candidate", params: { name: r.name, candidate: c.id } });
    },
  });
  return (
    <span className="lab-freeze">
      <button onClick={() => freeze.mutate()} disabled={freeze.isPending}>
        {freeze.isPending ? "Freezing…" : `Freeze development v${version} as a candidate`}
      </button>
      <Refusal error={freeze.error} />
    </span>
  );
}

function IntegrationSummary({ r, lab, head, writer }: { r: RepoInfo; lab: Lab; head: IntegrationHead; writer: boolean }) {
  const history = useIntegrationHistory(r);
  const changes = useQuery({ queryKey: k(r.name, "changes"), queryFn: () => labApi.changes(r.name), refetchInterval: POLL });
  const titles = new Map(changes.data?.changes.map((c) => [c.id, c.title]) ?? []);
  return (
    <section aria-labelledby="integration-title">
      <div className="section-head">
        <h3 id="integration-title">Development (integration)</h3>
        <span className="muted small">The shared development state, in the order the server accepted changes. Not validated and not released.</span>
        <span className="spacer" />
        <Link className="small" to="/repos/$name/lab/integration" params={{ name: r.name }} search={{}}>
          History and files
        </Link>
      </div>
      <IntegrationHistory r={r} entries={(history.data?.history ?? []).slice(0, 5)} titles={titles} loading={history.isPending} />
      {writer && (
        <div className="row">
          <FreezeButton r={r} lab={lab} version={head.version} />
          <span className="muted small">Freezing copies this exact development version into a release candidate for the configured checks.</span>
        </div>
      )}
    </section>
  );
}

function IntegrationHistory({ r, entries, titles, loading, selected }: { r: RepoInfo; entries: IntegrationEntryT[]; titles: Map<string, string>; loading: boolean; selected?: string }) {
  if (loading) return <span className="spinner" aria-label="Loading development history" />;
  if (!entries.length) return <p className="muted small">Nothing integrated yet.</p>;
  return (
    <ol className="lab-list" aria-label="Development history">
      {entries.map((e) => (
        <li key={e.version} className={selected === e.revision.id ? "selected" : undefined}>
          <span className="lab-list-main">
            <strong>
              v{e.version} ·{" "}
              {e.source ? (
                <Link to="/repos/$name/lab/changes/$change" params={{ name: r.name, change: e.source.change }} search={{ rev: e.source.revision.id }}>
                  {titles.get(e.source.change) ?? shortRev(e.source.change)}
                </Link>
              ) : (
                "Lab created"
              )}
            </strong>
            <span className="muted small">
              {e.author ? `by ${e.author.name}` : ""}
              {e.integratedBy && e.author && e.integratedBy.id !== e.author.id ? `, integrated by ${e.integratedBy.name}` : ""} · {ago(e.at)} · <code>{shortRev(e.revision.id)}</code>
            </span>
          </span>
          <Link className="button small" to="/repos/$name/lab/integration" params={{ name: r.name }} search={{ rev: e.revision.id }} aria-label={`View files of development v${e.version}`}>
            View files
          </Link>
        </li>
      ))}
    </ol>
  );
}
type IntegrationEntryT = Awaited<ReturnType<typeof labApi.integration>>["history"][number];

export function LabIntegrationPage() {
  const { name } = useParams({ strict: false }) as { name: string };
  return <RepoShell name={name} tab="lab">{(r) => <LabFrame r={r}>{(lab) => <IntegrationView r={r} lab={lab} />}</LabFrame>}</RepoShell>;
}

function IntegrationView({ r, lab }: { r: RepoInfo; lab: Lab }) {
  const history = useIntegrationHistory(r, !!lab.integration);
  const changes = useQuery({ queryKey: k(r.name, "changes"), queryFn: () => labApi.changes(r.name), refetchInterval: POLL });
  const search = useSearch({ strict: false }) as { rev?: string; file?: string };
  const titles = new Map(changes.data?.changes.map((c) => [c.id, c.title]) ?? []);
  if (!lab.integration || workflowOf(lab) !== "integration")
    return (
      <div className="empty-card" role="status">
        <strong>This lab has no shared development head</strong>
        <span>{lab.integration ? "It uses the checkpoints workflow: candidates are composed from selected shared revisions." : "This server runs an earlier version of the lab API."}</span>
        <Link to="/repos/$name/lab" params={{ name: r.name }}>
          Back to the lab
        </Link>
      </div>
    );
  const entries = history.data?.history ?? [];
  const rev = search.rev ?? lab.integration.revision.id;
  const at = entries.findIndex((e) => e.revision.id === rev);
  const previous = at >= 0 ? entries[at + 1]?.revision.id : undefined;
  return (
    <div className="lab">
      <LabHead r={r} lab={lab} title="Development (integration)" sub={<span>Development</span>} />
      <p className="small">
        Development is at <strong>v{lab.integration.version}</strong> (<code>{shortRev(lab.integration.revision.id)}</code>). The release channel is separate: {lab.channel.name} v{lab.channel.version}.
      </p>
      {lab.permission !== "read" && <FreezeButton r={r} lab={lab} version={at >= 0 ? entries[at].version : lab.integration.version} />}
      {history.error && <LoadError what="development history" error={history.error} retry={() => history.refetch()} busy={history.isFetching} />}
      <IntegrationHistory r={r} entries={entries} titles={titles} loading={history.isPending} selected={rev} />
      <SnapshotFiles
        r={r}
        rev={rev}
        from={previous}
        file={search.file}
        title={at >= 0 ? `Files at development v${entries[at].version}` : `Files at ${shortRev(rev)}`}
        fileLink={(path, active, children) => (
          <Link to="/repos/$name/lab/integration" params={{ name: r.name }} search={{ rev, file: path }} className={active ? "active" : undefined} aria-current={active ? "true" : undefined}>
            {children}
          </Link>
        )}
      />
    </div>
  );
}

// Files of one immutable snapshot, marked against an earlier one, with the chosen file's
// changes.
function SnapshotFiles({ r, rev, from, file, title, fileLink }: { r: RepoInfo; rev: string; from?: string; file?: string; title: string; fileLink: (path: string, active: boolean, children: ReactNode) => ReactNode }) {
  const manifest = useQuery({ queryKey: k(r.name, "manifest", rev), queryFn: () => labApi.manifest(r.name, rev), staleTime: Infinity });
  const diff = useQuery({ queryKey: k(r.name, "diff", rev, from), queryFn: () => labApi.diff(r.name, rev, from), staleTime: Infinity, enabled: !!from });
  const status = new Map(diff.data?.files.map((f) => [f.path, f.status]) ?? []);
  const paths = [...(manifest.data?.entries.map((e) => e.path) ?? []), ...(diff.data?.files.filter((f) => f.status === "deleted").map((f) => f.path) ?? [])].sort();
  return (
    <section className="lab-browser" aria-label={title}>
      <div className="section-head">
        <h3>{title}</h3>
        {from && <span className="muted small">Marked against the previous version ({shortRev(from)}).</span>}
      </div>
      {manifest.isPending && <span className="spinner" aria-label="Loading files" />}
      {manifest.error && <LoadError what="these files" error={manifest.error} retry={() => manifest.refetch()} busy={manifest.isFetching} />}
      {manifest.data && paths.length === 0 && <p className="muted small">No files.</p>}
      {paths.length > 0 && (
        <div className="lab-editor">
          <ul className="lab-filelist" aria-label={title}>
            {paths.map((p) => (
              <li key={p}>
                {fileLink(
                  p,
                  p === file,
                  <>
                    <span className={`lab-path${status.get(p) === "deleted" ? " lab-deleted" : ""}`}>{p}</span>
                    {status.get(p) && <span className={`tag lab-${status.get(p)}`}>{status.get(p)}</span>}
                  </>,
                )}
              </li>
            ))}
          </ul>
          <div className="lab-pane">{file ? from ? <FileDiff r={r} from={from} to={rev} path={file} /> : <FileDiff r={r} from={rev} to={rev} path={file} /> : <p className="muted small">Choose a file.</p>}</div>
        </div>
      )}
    </section>
  );
}
