import DOMPurify from "dompurify";
import { marked } from "marked";

// Separate from util.ts so the parser and sanitizer load with the PR page, not the inbox.
export function markdown(src: string): string {
  return DOMPurify.sanitize(marked.parse(src, { async: false, gfm: true, breaks: true }) as string);
}
