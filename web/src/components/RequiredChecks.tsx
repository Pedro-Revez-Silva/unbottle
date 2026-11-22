import { ApiError, type RequiredCheck } from "../lib/api";
import { short } from "../lib/util";

export const requiredChecksBlocker = (b: string) => b.startsWith("required checks have not passed on ");

function stateWords(c: RequiredCheck) {
  switch (c.state) {
    case "passed":
      return "passed";
    case "missing":
      return "no passing result on this version";
    case "running":
      return "still running";
    case "failed":
      return "failed";
    case "neutral":
      return "neutral, which is not a pass";
    case "skipped":
      return "skipped, which is not a pass";
  }
}

export function requiredCheckWords(c: RequiredCheck) {
  return c.commit ? `${stateWords(c)} (${short(c.commit)})` : stateWords(c);
}

const unmetOf = (e: unknown) =>
  e instanceof ApiError ? ((e.data.requiredChecks as RequiredCheck[] | undefined) ?? []).filter((c) => c.state !== "passed") : [];

export function checksRefusal(e: ApiError) {
  return unmetOf(e).length ? "Its protection rule requires checks that haven't passed on this version (listed below)." : `${e.message}.`;
}

export function refusedBlockers(e: ApiError) {
  const blockers = ((e.data.blockers as string[] | undefined) ?? [e.message]).filter((b) => !requiredChecksBlocker(b));
  return unmetOf(e).length ? [...blockers, "required checks have not passed"] : blockers;
}

export function RefusedChecks({ error }: { error: unknown }) {
  const unmet = unmetOf(error);
  if (!unmet.length) return null;
  return (
    <ul className="blockers" aria-label="Required checks not passed">
      {unmet.map((c) => (
        <li key={c.name}>
          <code>{c.name}</code> {requiredCheckWords(c)}
        </li>
      ))}
    </ul>
  );
}

export function RequiredChecksList({ checks }: { checks?: RequiredCheck[] }) {
  if (!checks?.length) return null;
  const unmet = checks.filter((c) => c.state !== "passed").length;
  return (
    <div className="required-checks">
      <p className="small">{unmet ? `${unmet} of ${checks.length} required check${checks.length === 1 ? "" : "s"} not passed:` : "Every required check passed:"}</p>
      <ul aria-label="Required checks">
        {checks.map((c) => (
          <li key={c.name} className={c.state === "passed" ? "good-text" : "warn"}>
            <code>{c.name}</code> {requiredCheckWords(c)}
          </li>
        ))}
      </ul>
    </div>
  );
}
