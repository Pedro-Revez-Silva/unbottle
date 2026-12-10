import { useEffect, useState } from "react";
import type { AuthMode } from "../lib/api";
import { announce } from "../lib/identity";
import { ThemeButton, ThemeHint, useTheme } from "./ThemeToggle";
import { Icon } from "./Icons";
import overviewDark from "../assets/showcase/showcase-overview-dark.png";
import overviewLight from "../assets/showcase/showcase-overview-light.png";
import walkthroughDark from "../assets/showcase/showcase-walkthrough-dark.png";
import walkthroughLight from "../assets/showcase/showcase-walkthrough-light.png";
import videoDark from "../assets/showcase/showcase-video-dark.png";
import videoLight from "../assets/showcase/showcase-video-light.png";

const GITHUB_URL = "https://github.com/Pedro-Revez-Silva/unbottle";

const PREVIEWS = [
  {
    id: "overview",
    label: "Overview & comparisons",
    src: { dark: overviewDark, light: overviewLight },
    alt: "Unbottle PR Overview showing authored walkthrough sections, a before-and-after comparison slider, checks, and an interactive Mermaid diagram",
    caption: "Authored walkthrough sections paired with an interactive before/after comparison slider and linked Mermaid diagram.",
  },
  {
    id: "walkthrough",
    label: "Moved code & walkthroughs",
    src: { dark: walkthroughDark, light: walkthroughLight },
    alt: "Unbottle diff viewer showing moved code blocks highlighted in purple with links back to their original file and line",
    caption: "Moved code blocks are detected across files, highlighted in purple, and linked directly to their source lines.",
  },
  {
    id: "video",
    label: "Video chapters & follow-along",
    src: { dark: videoDark, light: videoLight },
    alt: "Unbottle PR media panel playing a chaptered walkthrough recording that highlights the corresponding code line in the diff",
    caption: "Video chapters and diagram steps follow along in code, highlighting the exact file and line as they play.",
  },
] as const;

const FEATURES = [
  {
    badge: "Walkthroughs",
    icon: "panel-left",
    title: "Read PRs in logical order",
    body: "Group hunks into authored walkthrough sections instead of alphabetical file dumps. Every changed hunk is accounted for so nothing hides.",
  },
  {
    badge: "Evidence",
    icon: "film",
    title: "Video, comparisons & diagrams",
    body: "Attach screen recordings, before/after sliders, and interactive Mermaid diagrams linked straight to the diff lines they explain.",
  },
  {
    badge: "Big diffs",
    icon: "move-right",
    title: "Full diffs & moved code",
    body: "Computed from a local Git mirror with zero truncation, virtualized rendering, and linked move blocks so refactors do not look like rewrites.",
  },
  {
    badge: "Force-pushes",
    icon: "bookmark-check",
    title: "Review across rebases",
    body: "Every reviewed commit is pinned so you can inspect exact changes since your last review, even after history rewrites.",
  },
  {
    badge: "GitHub sync",
    icon: "refresh-cw",
    title: "Durable reviews & Inbox",
    body: "Comments, approvals, suggestions, CI checks, and stacked PRs sync durably with GitHub, organized by what needs your attention next.",
  },
  {
    badge: "Git server",
    icon: "git-branch",
    title: "Native Git hosting & agent changes",
    body: "Host Git repositories directly in Unbottle without GitHub, with concurrent agent changes, live overlap checks, and reviewed merges.",
  },
] as const;

export function LandingPage({ mode, reason }: { mode?: AuthMode; reason?: string }) {
  const next = encodeURIComponent(location.pathname + location.search);
  useEffect(() => announce(), []);
  const workos = mode === "workos";
  const [activePreview, setActivePreview] = useState(0);
  const theme = useTheme();
  const preview = PREVIEWS[activePreview] ?? PREVIEWS[0];

  return (
    <div className="landing">
      <header className="landing-header">
        <div className="landing-brand">
          <span className="brand-mark" aria-hidden="true">
            <Icon name="brand" size={22} />
          </span>
          <span className="landing-name">Unbottle</span>
          <span className="pill">Open source · MIT</span>
        </div>
        <nav className="landing-nav" aria-label="Links">
          <a href={GITHUB_URL} target="_blank" rel="noreferrer">
            GitHub
            <Icon name="arrow-up-right" size={13} />
          </a>
          <ThemeButton />
        </nav>
      </header>

      <main className="landing-main">
        <section className="landing-hero">
          <p className="eyebrow landing-eyebrow">Code review, told as a story</p>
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

        <section className="landing-section" aria-labelledby="landing-preview-heading">
          <h2 id="landing-preview-heading" className="landing-section-title">
            Inside a pull request
          </h2>
          <figure className="landing-shot">
            <div className="landing-frame">
              <div className="landing-frame-bar">
                <div className="landing-tabs" role="tablist" aria-label="Product screenshots">
                  {PREVIEWS.map((item, idx) => (
                    <button key={item.id} type="button" role="tab" aria-selected={idx === activePreview} onClick={() => setActivePreview(idx)}>
                      {item.label}
                    </button>
                  ))}
                </div>
                <ThemeHint />
              </div>
              <img src={preview.src[theme]} alt={preview.alt} width={1440} height={900} />
            </div>
            <figcaption className="muted">{preview.caption}</figcaption>
          </figure>
        </section>

        <section className="landing-section" aria-labelledby="landing-features-heading">
          <h2 id="landing-features-heading" className="landing-section-title">
            What Unbottle does
          </h2>
          <div className="landing-grid">
            {FEATURES.map((f) => (
              <article className="landing-feature" key={f.badge}>
                <Icon name={f.icon} size={20} />
                <span className="eyebrow">{f.badge}</span>
                <h3>{f.title}</h3>
                <p>{f.body}</p>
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
