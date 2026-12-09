import { useEffect } from "react";
import type { AuthMode } from "../lib/api";
import { announce } from "../lib/identity";

const GITHUB_URL = "https://github.com/Pedro-Revez-Silva/unbottle";

const FEATURES = [
  {
    badge: "Walkthroughs",
    accent: "accent",
    title: "Read PRs in logical order",
    body: "Group hunks into authored walkthrough sections instead of alphabetical file dumps. Every changed hunk is accounted for so nothing hides.",
  },
  {
    badge: "Evidence",
    accent: "add",
    title: "Video, comparisons & diagrams",
    body: "Attach screen recordings, before/after sliders, and interactive Mermaid diagrams linked straight to the diff lines they explain.",
  },
  {
    badge: "Big diffs",
    accent: "move",
    title: "Full diffs & moved code",
    body: "Computed from a local Git mirror with zero truncation, virtualized rendering, and linked move blocks so refactors do not look like rewrites.",
  },
  {
    badge: "Force-pushes",
    accent: "accent",
    title: "Review across rebases",
    body: "Every reviewed commit is pinned so you can inspect exact changes since your last review, even after history rewrites.",
  },
  {
    badge: "GitHub sync",
    accent: "add",
    title: "Durable reviews & Inbox",
    body: "Comments, approvals, suggestions, CI checks, and stacked PRs sync durably with GitHub, organized by what needs your attention next.",
  },
  {
    badge: "Git server",
    accent: "move",
    title: "Native Git hosting & agent changes",
    body: "Host Git repositories directly in Unbottle without GitHub, with concurrent agent changes, live overlap checks, and reviewed merges.",
  },
] as const;

export function LandingPage({ mode, reason }: { mode?: AuthMode; reason?: string }) {
  const next = encodeURIComponent(location.pathname + location.search);
  useEffect(() => announce(), []);
  const workos = mode === "workos";

  return (
    <div className="landing">
      <header className="landing-header">
        <div className="landing-brand">
          <span className="brand-mark" aria-hidden="true">U</span>
          <span className="landing-name">Unbottle</span>
          <span className="tag">Open source · MIT</span>
        </div>
        <nav className="landing-nav" aria-label="Links">
          <a href={GITHUB_URL} target="_blank" rel="noreferrer">
            GitHub
          </a>
        </nav>
      </header>

      <main className="landing-main">
        <section className="landing-hero">
          <h1>Code review and Git hosting built for humans and agents.</h1>
          <p className="landing-lead">
            Connect GitHub repositories to review large pull requests as structured walkthroughs with
            video, before/after comparisons, and linked diagrams — or host Git repositories directly
            in Unbottle for concurrent agent workflows.
          </p>

          {reason === "not_member" && (
            <p className="landing-alert warn" role="alert">
              Your access to this workspace has ended. If that's unexpected, ask your administrator.
            </p>
          )}

          <div className="landing-actions">
            <a className="button primary big" href={`/auth/login?return_to=${next}`}>
              {workos ? "Sign in to Unbottle" : "Sign in with GitHub"}
            </a>
            <a className="button big" href={GITHUB_URL} target="_blank" rel="noreferrer">
              View source on GitHub
            </a>
          </div>

          <p className="landing-note muted small">
            {workos
              ? "Use any sign-in method this server offers. Workspace membership is checked after sign-in, and each repository keeps its own permissions: GitHub's or grants in Unbottle."
              : "Unbottle acts on GitHub as you, with your repository permissions."}
          </p>
        </section>

        <section className="landing-section" aria-labelledby="landing-features-heading">
          <h2 id="landing-features-heading" className="landing-section-title">
            What Unbottle does
          </h2>
          <div className="landing-grid">
            {FEATURES.map((f) => (
              <article className="landing-card" key={f.badge}>
                <span className={`landing-badge landing-badge-${f.accent}`}>{f.badge}</span>
                <h3>{f.title}</h3>
                <p className="muted">{f.body}</p>
              </article>
            ))}
          </div>
        </section>
      </main>

      <footer className="landing-footer muted small">
        <span>Unbottle · Open source under the MIT License</span>
        <a href={GITHUB_URL} target="_blank" rel="noreferrer">
          github.com/Pedro-Revez-Silva/unbottle
        </a>
      </footer>
    </div>
  );
}
