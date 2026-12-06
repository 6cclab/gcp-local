// A JSON document in a panel, edited and saved whole: the editor with the
// changed lines marked, a footer with its state (invalid JSON, the schema's
// problems, or valid) and Delete, Revert and Save. The generic resource
// editor, a Realtime Database value and a Firestore document all use it.

import { useEffect, useState, type ReactNode } from "react";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardDescription, CardFooter, CardHeader, CardTitle } from "@/components/ui/card";
import { checkJson, type JsonCheck, type Problem } from "@/lib/edit";
import { problemRanges } from "@/lib/jsonsource";
import { notify } from "@/ui";
import { CodeEditor } from "./code-editor";

/** The state of a document's text, as the footer shows it. */
export function JsonStatus({ check }: { check: JsonCheck }) {
  if (check.error) return <Badge variant="destructive">invalid JSON</Badge>;
  if (check.problems.length) return <Badge variant="warn">{check.problems.length === 1 ? "1 problem" : `${check.problems.length} problems`}</Badge>;
  return <Badge variant="ok">valid</Badge>;
}

export interface JsonEditPanelProps {
  title: ReactNode;
  meta?: ReactNode;
  /** The editor's accessible name: "Topic as JSON". */
  label: string;
  /** The saved text. The editor starts from it, and goes back to it when it changes. */
  start: string;
  onSave: (value: unknown, text: string) => Promise<void> | void;
  onDelete?: () => void;
  /** What the footer says when the text is valid: a fact about saving, or
   *  what changed. */
  note?: string | ((value: unknown) => string);
  saveLabel?: string;
  /** A new resource can be saved as it starts. */
  saveUnchanged?: boolean;
  /** Whether a parsed value saves nothing. By default, the text being the
   *  saved text; a resource compares its fields, so reformatting isn't a change. */
  isUnchanged?: (value: unknown) => boolean;
  /** Why saving can't happen yet; shown in place of the note. */
  blocked?: string;
  /** The text has to be a JSON object. */
  object?: boolean;
  /** The schema's problems with a parsed value. */
  validate?: (value: unknown) => Problem[];
  onCursor?: (pos: number, text: string) => void;
}

export function JsonEditPanel({ title, meta, label, start, onSave, onDelete, note, saveLabel = "Save", saveUnchanged, isUnchanged, blocked, object, validate, onCursor }: JsonEditPanelProps) {
  const [text, setText] = useState(start);
  const [busy, setBusy] = useState(false);
  useEffect(() => setText(start), [start]);

  const check = checkJson(text, { object, validate });
  const dirty = text !== start;
  const unchanged = check.value !== undefined && isUnchanged ? isUnchanged(check.value) : !dirty;
  const canSave = check.value !== undefined && check.problems.length === 0 && !blocked && !busy && (saveUnchanged || !unchanged);
  const hint = blocked || check.error || check.problems[0]?.message || (typeof note === "function" ? (check.value !== undefined ? note(check.value) : "") : note ?? "");

  const save = async () => {
    if (!canSave) return;
    setBusy(true);
    try {
      await onSave(check.value, text);
    } catch (e) {
      notify((e as Error).message, true);
    } finally {
      setBusy(false);
    }
  };
  const lint = validate
    ? (t: string) => problemRanges(t, checkJson(t, { object, validate }).problems).map((p) => ({ from: p.from, to: p.to, severity: "error" as const, message: p.message }))
    : undefined;

  return (
    <Card>
      <CardHeader>
        <CardTitle>{title}</CardTitle>
        {meta && <CardDescription className="ml-auto">{meta}</CardDescription>}
      </CardHeader>
      <CodeEditor label={label} value={text} onChange={setText} original={start} parseErrors lint={lint} onSave={save} onCursor={onCursor} />
      <CardFooter>
        <JsonStatus check={check} />
        <span className="truncate font-mono text-xs text-faint">{hint}</span>
        <span className="flex-1" />
        {onDelete && (
          <Button variant="destructive" onClick={onDelete}>
            Delete
          </Button>
        )}
        <Button disabled={!dirty} onClick={() => setText(start)}>
          Revert
        </Button>
        <Button variant="default" disabled={!canSave} onClick={save}>
          {saveLabel}
        </Button>
      </CardFooter>
    </Card>
  );
}
