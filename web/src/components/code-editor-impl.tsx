// The code editor itself, on CodeMirror 6: JSON with its syntax
// errors and the schema's problems underlined, SQL, and read-only views of
// JSON. Colors come from the design tokens.

import { indentWithTab } from "@codemirror/commands";
import { json, jsonParseLinter } from "@codemirror/lang-json";
import { sql } from "@codemirror/lang-sql";
import { HighlightStyle, syntaxHighlighting } from "@codemirror/language";
import { linter, type Diagnostic } from "@codemirror/lint";
import { unifiedMergeView } from "@codemirror/merge";
import { EditorView, keymap } from "@codemirror/view";
import { tags as t } from "@lezer/highlight";
import CodeMirror, { type Extension } from "@uiw/react-codemirror";
import { cn } from "cn";
import { useMemo, useRef } from "react";

const theme = EditorView.theme(
  {
    "&": { backgroundColor: "transparent", color: "var(--foreground)", fontSize: "12.5px", height: "100%" },
    "&.cm-focused": { outline: "none" },
    ".cm-scroller": { fontFamily: "var(--font-mono)", lineHeight: "22px" },
    ".cm-content": { padding: "10px 0", caretColor: "var(--foreground)" },
    ".cm-line": { padding: "0 16px 0 4px" },
    ".cm-cursor, .cm-dropCursor": { borderLeftColor: "var(--foreground)", borderLeftWidth: "1.5px" },
    "&.cm-focused .cm-selectionBackground, .cm-selectionBackground, .cm-content ::selection": {
      backgroundColor: "color-mix(in oklab, var(--primary) 35%, transparent)",
    },
    ".cm-gutters": { backgroundColor: "transparent", border: "none", color: "var(--faint)" },
    ".cm-lineNumbers .cm-gutterElement": { minWidth: "44px", padding: "0 8px 0 0" },
    ".cm-activeLine": { backgroundColor: "transparent", boxShadow: "inset 2px 0 0 var(--primary)" },
    ".cm-activeLineGutter": { backgroundColor: "transparent", color: "var(--muted-foreground)" },
    "&.cm-focused .cm-matchingBracket": { backgroundColor: "var(--accent)", outline: "1px solid var(--border)" },
    "&:not(.cm-focused) .cm-matchingBracket, &:not(.cm-focused) .cm-nonmatchingBracket": { backgroundColor: "transparent", outline: "none" },
    // The lines changed against the original (merge view), as the old gutter
    // marked them, and the lines taken out.
    ".cm-changedLine": { backgroundColor: "color-mix(in oklab, var(--ok) 8%, transparent)" },
    ".cm-changedText": { background: "none" },
    ".cm-changeGutter": { width: "3px", paddingLeft: "0" },
    ".cm-changedLineGutter": { backgroundColor: "var(--ok)" },
    ".cm-deletedChunk": { backgroundColor: "color-mix(in oklab, var(--destructive) 8%, transparent)", color: "var(--muted-foreground)" },
    ".cm-deletedChunk .cm-deletedText": { background: "none" },
    ".cm-deletedLineGutter": { backgroundColor: "var(--destructive)" },
    // Problems: a wavy underline, and the message on hover.
    ".cm-lintRange-error": { backgroundImage: "none", textDecoration: "underline wavy var(--destructive)", textUnderlineOffset: "3px" },
    ".cm-lintRange-warning": { backgroundImage: "none", textDecoration: "underline wavy var(--warn)", textUnderlineOffset: "3px" },
    ".cm-tooltip": { backgroundColor: "var(--popover)", color: "var(--popover-foreground)", border: "1px solid var(--border)", borderRadius: "8px", overflow: "hidden" },
    ".cm-tooltip-lint": { fontFamily: "var(--font-sans)", fontSize: "12px" },
    ".cm-diagnostic": { padding: "6px 10px", borderLeft: "none" },
    ".cm-diagnostic-error": { color: "var(--destructive)" },
    ".cm-diagnostic-warning": { color: "var(--warn)" },
    ".cm-panels": { backgroundColor: "var(--card)", color: "var(--foreground)" },
    ".cm-panels.cm-panels-top": { borderBottom: "1px solid var(--border)" },
    ".cm-searchMatch": { backgroundColor: "color-mix(in oklab, var(--warn) 25%, transparent)" },
    ".cm-placeholder": { color: "var(--faint)" },
  },
  { dark: true },
);

// The old highlighter's colors: keys in ink, strings green, other values
// amber, punctuation faint.
const highlight = HighlightStyle.define([
  { tag: t.propertyName, color: "var(--foreground)" },
  { tag: [t.string, t.special(t.string)], color: "var(--syntax-string)" },
  { tag: [t.number, t.bool, t.null, t.atom], color: "var(--warn)" },
  { tag: [t.punctuation, t.separator, t.bracket, t.squareBracket, t.brace], color: "var(--faint)" },
  { tag: t.keyword, color: "var(--info)" },
  { tag: [t.comment, t.lineComment, t.blockComment], color: "var(--faint)", fontStyle: "italic" },
  { tag: t.operator, color: "var(--muted-foreground)" },
]);

export type Lint = (text: string) => Diagnostic[];

export interface CodeEditorProps {
  value: string;
  onChange?: (text: string) => void;
  /** The accessible name of the text: "Topic as JSON". */
  label: string;
  language?: "json" | "sql" | "text";
  /** Marks the lines that differ from this text. */
  original?: string;
  readOnly?: boolean;
  /** JSON only: underline syntax errors. Off for text that only may be JSON (a message body). */
  parseErrors?: boolean;
  /** More problems to underline, from the text. */
  lint?: Lint;
  /** ⌘S / Ctrl+S. */
  onSave?: () => void;
  /** Where the cursor is, as an offset into the text it is in. */
  onCursor?: (pos: number, text: string) => void;
  /** The full editor filling its panel, or a compact box in a form. */
  variant?: "panel" | "field";
  /** Line numbers; a panel has them, a field doesn't. */
  lineNumbers?: boolean;
  /** Wrap long lines; a field does, a panel scrolls. */
  wrap?: boolean;
  className?: string;
}

export function CodeEditor({ value, onChange, label, language = "json", original, readOnly, parseErrors, lint, onSave, onCursor, variant = "panel", lineNumbers = variant === "panel", wrap = variant === "field", className }: CodeEditorProps) {
  // Callbacks change every render; the extensions read the latest through refs.
  const save = useRef(onSave);
  save.current = onSave;
  const cursor = useRef(onCursor);
  cursor.current = onCursor;
  const lintRef = useRef(lint);
  lintRef.current = lint;
  const hasLint = !!lint;

  const extensions = useMemo(() => {
    const ext: Extension[] = [
      theme,
      syntaxHighlighting(highlight),
      EditorView.contentAttributes.of({ "aria-label": label }),
      keymap.of([indentWithTab, { key: "Mod-s", preventDefault: true, run: () => (save.current?.(), true) }]),
      EditorView.updateListener.of((u) => {
        if (u.selectionSet || u.docChanged) cursor.current?.(u.state.selection.main.head, u.state.doc.toString());
      }),
    ];
    if (language === "json") ext.push(json());
    if (language === "sql") ext.push(sql());
    if (language === "json" && parseErrors) ext.push(linter(jsonParseLinter(), { delay: 150 }));
    if (hasLint) ext.push(linter((view) => lintRef.current?.(view.state.doc.toString()) ?? [], { delay: 150 }));
    if (original !== undefined) ext.push(unifiedMergeView({ original, mergeControls: false, highlightChanges: false, syntaxHighlightDeletions: true }));
    if (wrap) ext.push(EditorView.lineWrapping);
    return ext;
  }, [label, language, parseErrors, hasLint, original, wrap]);

  return (
    <CodeMirror
      value={value}
      onChange={onChange}
      readOnly={readOnly}
      editable={!readOnly}
      theme="none"
      extensions={extensions}
      basicSetup={{
        lineNumbers,
        foldGutter: false,
        highlightActiveLine: variant === "panel" && !readOnly,
        highlightActiveLineGutter: variant === "panel" && !readOnly,
        autocompletion: false,
        highlightSelectionMatches: false,
        searchKeymap: true,
        tabSize: 2,
      }}
      className={cn(
        "min-h-0 overflow-hidden",
        variant === "panel" && "flex-1 [&_.cm-editor]:h-full",
        variant === "field" &&
          "min-h-[132px] rounded-lg border border-input bg-background focus-within:border-ring focus-within:ring-3 focus-within:ring-ring/25 [&_.cm-content]:px-2! [&_.cm-editor]:min-h-[130px]",
        className,
      )}
    />
  );
}
