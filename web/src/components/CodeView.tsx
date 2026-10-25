import { memo, useState } from "react";
import { useHighlightFile, type Token } from "../lib/highlight";

// Rows rendered at first; a 1 MiB file can have tens of thousands of lines. A linked line
// further down is always included.
const FIRST = 3000;

// A text file from the code browser: numbered lines, highlighted in the worker. Long lines
// scroll sideways inside the box (the page never does); the numbers stay put. Content is
// always rendered as text, never as HTML.
export function CodeView({ id, path, lines, selected }: { id: string; path: string; lines: string[]; selected?: number }) {
  const tokens = useHighlightFile(id, path, lines);
  const [all, setAll] = useState(false);
  const count = all ? lines.length : Math.min(lines.length, Math.max(FIRST, (selected ?? 0) + 100));
  return (
    <>
      <div className="code-view" role="region" aria-label={`Contents of ${path}`} tabIndex={0}>
        <table>
          <tbody>
            {lines.slice(0, count).map((t, i) => (
              <CodeLine key={i} n={i + 1} text={t} tokens={tokens?.[i]} selected={selected === i + 1} />
            ))}
          </tbody>
        </table>
      </div>
      {count < lines.length && (
        <div className="file-note">
          <button onClick={() => setAll(true)}>
            Show all {lines.length.toLocaleString()} lines ({(lines.length - count).toLocaleString()} more)
          </button>
        </div>
      )}
    </>
  );
}

const CodeLine = memo(function CodeLine({ n, text, tokens, selected }: { n: number; text: string; tokens?: Token[]; selected: boolean }) {
  return (
    <tr id={`L${n}`} className={selected ? "selected" : undefined}>
      <td className="ln">
        <a href={`#L${n}`} aria-label={`Line ${n}`}>
          {n}
        </a>
      </td>
      <td className="code">
        {tokens
          ? tokens.map((tok, j) => (
              <span key={j} style={tok.c ? { color: tok.c } : undefined}>
                {tok.t}
              </span>
            ))
          : text}
      </td>
    </tr>
  );
});
