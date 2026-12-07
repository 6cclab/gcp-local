// Code editing for the console: JSON fields and panels, SQL, and read-only
// JSON. CodeMirror is most of the console's script, so it loads on the
// first screen that shows an editor, not with the app; until then a box of
// the same size holds its place.

import { cn } from "cn";
import { lazy, Suspense } from "react";
import type { CodeEditorProps } from "./code-editor-impl";

export type { CodeEditorProps, Lint } from "./code-editor-impl";

const Impl = lazy(() => import("./code-editor-impl").then((m) => ({ default: m.CodeEditor })));

export function CodeEditor(props: CodeEditorProps) {
  const field = props.variant === "field";
  const placeholder = <div aria-busy="true" className={cn("min-h-0", field ? "min-h-[132px] rounded-lg border border-input bg-background" : "flex-1", props.className)} />;
  return (
    <Suspense fallback={placeholder}>
      <Impl {...props} />
    </Suspense>
  );
}

/** JSON in a form field: highlighted, with syntax errors underlined when it
 *  has to be JSON. */
export function JsonField(props: Omit<CodeEditorProps, "language" | "variant">) {
  return <CodeEditor {...props} language="json" variant="field" />;
}

/** Read-only JSON (a log entry, a payload), highlighted, long lines
 *  wrapped. Takes a value, or text that's already JSON. */
export function JsonViewer({ value, label, className }: { value: unknown; label: string; className?: string }) {
  const text = typeof value === "string" ? value : JSON.stringify(value, null, 2);
  return <CodeEditor value={text} label={label} readOnly lineNumbers={false} wrap className={cn("[&_.cm-content]:py-3! [&_.cm-content]:pl-3! [&_.cm-editor]:text-sm! [&_.cm-scroller]:leading-5!", className)} />;
}

/** SQL in a form field. */
export function SqlField(props: Omit<CodeEditorProps, "language" | "variant" | "parseErrors">) {
  return <CodeEditor {...props} language="sql" variant="field" />;
}
