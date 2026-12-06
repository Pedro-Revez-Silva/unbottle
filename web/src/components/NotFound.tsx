import { Link } from "@tanstack/react-router";
import { useEffect, type ReactNode } from "react";
import { AppBar } from "./AppBar";

const unreachable = "It doesn't exist here, or you don't have access to it.";

export function RecoveryPage({ title, detail = unreachable, children }: { title: string; detail?: ReactNode; children?: ReactNode }) {
  useEffect(() => {
    document.title = `${title} · Unbottle`;
    return () => void (document.title = "Unbottle");
  }, [title]);
  return (
    <>
      <AppBar />
      <main className="recovery-page">
        <div className="state-card" role="alert">
          <h1>{title}</h1>
          <p className="muted">{detail}</p>
          <div className="row">
            {children}
            <Link to="/" className={children ? "button" : "button primary"}>
              Go to the Inbox
            </Link>
            <Link to="/repos" className="button">
              Browse repositories
            </Link>
          </div>
        </div>
      </main>
    </>
  );
}

export function PageNotFound() {
  return <RecoveryPage title="Page not found" />;
}
