import { Component, type ErrorInfo, type ReactNode } from "react";

type State = { error: Error | null };

export class ErrorBoundary extends Component<{ children: ReactNode }, State> {
  state: State = { error: null };

  static getDerivedStateFromError(error: Error): State {
    return { error };
  }

  componentDidCatch(error: Error, info: ErrorInfo) {
    console.error("Uncaught UI error:", error, info.componentStack);
  }

  render() {
    if (!this.state.error) return this.props.children;
    return (
      <div className="recovery" role="alert">
        <h1>Something went wrong</h1>
        <p className="muted">Unbottle hit an unexpected error rendering this page. Reloading usually recovers it.</p>
        <div className="row">
          <button className="primary" onClick={() => location.reload()}>
            Reload page
          </button>
          <a className="button" href="/">
            Go to the Inbox
          </a>
        </div>
      </div>
    );
  }
}
