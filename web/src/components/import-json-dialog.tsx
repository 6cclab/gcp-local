// Importing a JSON file: pick it, see what it holds, then write it. The
// Firestore and Realtime Database imports differ only in how they read the
// file and write what's in it.

import { useId, useState, type ReactNode } from "react";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Field, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { notify } from "@/ui";
import { AppDialog } from "./dialogs";

export interface Parsed<T> {
  data: T;
  /** How much the file holds, short: "2 documents". */
  count: string;
  /** More about it: "keyed by ID, 1041 to 1042". */
  summary: string;
}

export function ImportJsonDialog<T>({ title, description, note, parse, run, onClose }: {
  title: string;
  description: ReactNode;
  /** What importing does to what's already there. */
  note: ReactNode;
  /** Reads the file's JSON; throws to say why it can't be imported. */
  parse: (json: unknown) => Parsed<T>;
  /** Writes it. It reports its own outcome; a throw is shown as it is. */
  run: (data: T) => Promise<void>;
  onClose: () => void;
}) {
  const [parsed, setParsed] = useState<Parsed<T> | { error: string } | null>(null);
  const [busy, setBusy] = useState(false);
  const ok = parsed && "data" in parsed ? parsed : null;
  const id = useId();

  const choose = async (f: File | null) => {
    setParsed(null);
    if (!f) return;
    try {
      setParsed(parse(JSON.parse(await f.text())));
    } catch (e) {
      setParsed({ error: `${f.name} can't be imported: ${(e as Error).message}` });
    }
  };
  const go = async () => {
    if (!ok) return;
    setBusy(true);
    try {
      await run(ok.data);
    } catch (e) {
      notify((e as Error).message, true);
    } finally {
      setBusy(false);
    }
  };

  return (
    <AppDialog
      title={title}
      description={description}
      onClose={onClose}
      actions={
        <>
          <Button onClick={onClose}>Cancel</Button>
          <Button variant="default" disabled={!ok || busy} onClick={go}>
            {busy ? "Importing…" : ok ? `Import ${ok.count}` : "Import"}
          </Button>
        </>
      }
    >
      <Field>
        <FieldLabel htmlFor={id}>JSON file</FieldLabel>
        <Input id={id} type="file" accept=".json,application/json" aria-label="JSON file to import" onChange={(e) => choose(e.target.files?.[0] ?? null)} />
      </Field>
      {parsed && "error" in parsed && <p role="alert" className="m-0 text-sm text-destructive [overflow-wrap:anywhere]">{parsed.error}</p>}
      {ok && (
        <div className="flex min-w-0 items-center gap-2.5">
          <Badge variant="ok">{ok.count}</Badge>
          <span className="truncate text-faint">{ok.summary}</span>
        </div>
      )}
      <p className="m-0 text-pretty text-muted-foreground">{note}</p>
    </AppDialog>
  );
}
