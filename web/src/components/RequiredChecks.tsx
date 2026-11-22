import type { ApiError, RequiredCheck } from "../lib/api";
import { short } from "../lib/util";

export const requiredChecksBlocker = (b: string) => b.startsWith("required checks have not passed on ");

function stateWords(c: RequiredCheck) {
  switch (c.state) {
    case "passed":
      return "passed";
    case "missing":
      return "not reported on this version";
    case "running":
      return "still running";
    case "failed":
      return "failed";
    case "neutral":
      return "neutral, which is not a pass";
    case "skipped":
      return "skipped, which is not a pass";
    case "passed_earlier":
      return "passed only on an earlier version";
  }
}

export function requiredCheckWords(c: RequiredCheck) {
  return c.commit ? `${stateWords(c)} (${short(c.commit)})` : stateWords(c);
}

export function checksRefusal(e: ApiError) {
  const checks = (e.data.requiredChecks as RequiredCheck[] | undefined) ?? [];
  const unmet = checks.filter((c) => c.state !== "passed");
  if (!unmet.length) return `${e.message}.`;
  return `Its protection rule requires checks that haven't passed: ${unmet.map((c) => `${c.name} ${requiredCheckWords(c)}`).join("; ")}.`;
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
