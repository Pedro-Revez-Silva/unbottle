import { useMemo } from "react";
import type { Annotation, Check } from "../lib/api";
import { markdown } from "../lib/markdown";
import { short } from "../lib/util";

export const checkOk = (c: Check) => ["success", "neutral", "skipped"].includes(c.conclusion);
const rank = (c: Check) => (c.status !== "completed" ? 1 : checkOk(c) ? 2 : 0);

export function checkState(c: Check) {
  return c.status !== "completed" ? "running" : c.conclusion === "success" ? "passed" : c.conclusion === "failure" ? "failed" : c.conclusion;
}

function sourceName(c: Check) {
  return c.source === "unbottle" ? "Unbottle" : "GitHub";
}

export function annotationPlace(a: Annotation) {
  const lines = a.endLine && a.endLine !== a.startLine ? `${a.startLine}–${a.endLine}` : `${a.startLine}`;
  return `${a.path}:${lines}${a.side === "left" ? " (old)" : ""}`;
}

function CheckDetails({ c }: { c: Check }) {
  const html = useMemo(() => (c.details ? markdown(c.details) : ""), [c.details]);
  if (!html && !c.annotations?.length) return null;
  return (
    <details className="check-details">
      <summary className="small">{c.annotations?.length ? `${c.annotations.length} finding${c.annotations.length === 1 ? "" : "s"}` : "Details"}</summary>
      {html && <div className="markdown small" dangerouslySetInnerHTML={{ __html: html }} />}
      {!!c.annotations?.length && (
        <ul className="check-findings small">
          {c.annotations.map((a, i) => (
            <li key={i} className={`level-${a.level}`}>
              <code>{annotationPlace(a)}</code> {a.title ? <b>{a.title}: </b> : null}
              {a.message}
            </li>
          ))}
        </ul>
      )}
    </details>
  );
}

function CheckRow({ c, mixed, unit, policy }: { c: Check; mixed: boolean; unit: string; policy?: "required" | "optional" }) {
  const earlier = (c.revisionsAgo ?? 0) > 0;
  const by = [c.reporter, c.agent].filter(Boolean).join(" · ");
  return (
    <div className={`check-row${earlier ? " earlier" : ""}`}>
      <div className="check-line">
        <span className={`check-dot ${c.status !== "completed" ? "running" : checkOk(c) ? "good" : "bad"}`} aria-hidden />
        {c.url ? (
          <a href={c.url} target="_blank" rel="noreferrer">
            {c.name}
          </a>
        ) : (
          <span>{c.name}</span>
        )}
        <span className="muted small">{checkState(c)}</span>
        {mixed && <span className="tag">{sourceName(c)}</span>}
        {policy && <span className="tag">{policy}</span>}
        {c.summary && <span className="muted small ellipsis">{c.summary}</span>}
        {!earlier && !!c.annotations?.length && <span className="tag">{c.annotations.length} in diff</span>}
      </div>
      {(by || earlier) && (
        <div className="muted small check-meta">
          {earlier && (
            <span className="check-earlier">
              on {short(c.commitSha ?? "")}, {c.revisionsAgo} {unit}
              {c.revisionsAgo === 1 ? "" : "s"} ago
              {c.annotationCount ? ` · ${c.annotationCount} finding${c.annotationCount === 1 ? "" : "s"} there` : ""}
            </span>
          )}
          {by && <span>by {by}</span>}
        </div>
      )}
      {!earlier && <CheckDetails c={c} />}
    </div>
  );
}

type ChecksListProps = { checks: Check[]; unit: "revision" | "head"; labelled?: boolean; required?: string[] };

export function ChecksList({ checks, unit, labelled = false, required }: ChecksListProps) {
  const current = checks.filter((c) => !c.revisionsAgo).sort((a, b) => rank(a) - rank(b));
  const earlier = checks.filter((c) => !!c.revisionsAgo);
  const mixed = labelled || new Set(checks.map((c) => c.source ?? "github")).size > 1;
  return (
    <div className="checks-list">
      {current.map((c, i) => (
        <CheckRow key={`c${i}`} c={c} mixed={mixed} unit={unit} policy={required && (required.includes(c.name) ? "required" : "optional")} />
      ))}
      {current.length === 0 && <p className="muted small">No checks on this {unit} yet.</p>}
      {earlier.length > 0 && (
        <>
          <p className="muted small checks-earlier-head">Earlier {unit}s, not this one:</p>
          {earlier.map((c, i) => (
            <CheckRow key={`e${i}`} c={c} mixed={mixed} unit={unit} />
          ))}
        </>
      )}
    </div>
  );
}
