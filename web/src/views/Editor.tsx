// design-studio: local-stack / Console {"screen":"editor"}
// design-studio: local-stack / Console {"screen":"aws-editor"}
// The generic editor: a resource as JSON, checked against the catalog's
// schema, with each field's docs beside it; and the warning before saving
// what Terraform manages.

import { CopyIcon } from "lucide-react";
import { useMemo, useState } from "react";
import { JsonEditPanel } from "@/components/json-edit-panel";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Empty } from "@/components/ui/empty";
import { fieldAt } from "@/lib/jsonsource";
import { cn } from "@/lib/utils";
import { useApp } from "../App";
import type { Type } from "../lib/catalog";
import { changedFields, fieldDocs, validate, type Obj } from "../lib/edit";
import { drift, hclDiff, type TFResource } from "../lib/terraform";
import { Dialog, notify } from "../ui";

export function Editor(props: {
  service: string;
  type: Type;
  schemaName: string;
  original: Obj;
  title: string;
  saveLabel?: string;
  blocked?: string; // why saving can't happen yet
  onSave: (after: Obj) => Promise<void>;
}) {
  const { catalog } = useApp();
  const start = useMemo(() => JSON.stringify(props.original, null, 2), [props.original]);
  const [current, setCurrent] = useState("");
  const docs = fieldDocs(catalog, props.service, props.schemaName);
  const isNew = props.saveLabel === "Create";

  return (
    <div className="grid min-h-0 flex-1 grid-cols-[minmax(0,1fr)_360px] gap-3">
      <JsonEditPanel
        title={props.title}
        meta={props.schemaName}
        label={`${props.title} as JSON`}
        start={start}
        object
        validate={(v) => validate(catalog, props.service, props.schemaName, v, props.original)}
        isUnchanged={(v) => changedFields(props.original, v as Obj).length === 0}
        saveUnchanged={isNew}
        note={(v) => {
          const changed = changedFields(props.original, v as Obj);
          return changed.length ? `${changed.join(", ")} changed` : isNew ? "" : "no changes";
        }}
        blocked={props.blocked}
        saveLabel={props.saveLabel}
        onSave={(v) => props.onSave(v as Obj)}
        onCursor={(pos, text) => setCurrent(fieldAt(text, pos))}
      />
      <Card>
        <CardHeader>
          <CardTitle>Fields</CardTitle>
          <CardDescription className="ml-auto">{props.schemaName}</CardDescription>
        </CardHeader>
        <CardContent>
          {[...docs].sort((a, b) => Number(b.name === current) - Number(a.name === current)).map((d) => (
            <div key={d.name} className={cn("border-b px-4 py-3", d.name === current && "bg-secondary")}>
              <div className="flex items-center gap-2 font-mono text-sm">
                <span>{d.name}</span>
                <span className="ml-auto text-xs text-faint">{d.type}</span>
              </div>
              {d.doc && <p className="mt-1 text-sm text-pretty text-muted-foreground">{d.doc.length > 280 ? d.doc.slice(0, 277) + "…" : d.doc}</p>}
            </div>
          ))}
          {docs.length === 0 && <Empty>The API's docs don't describe this resource's fields.</Empty>}
        </CardContent>
      </Card>
    </div>
  );
}

// design-studio: local-stack / Console {"screen":"drift"}
// design-studio: local-stack / Console {"screen":"aws-drift"}
/** Before saving a resource Terraform manages: what the next apply puts
 *  back, and the HCL change that would keep the edit. */
export function DriftDialog({ tf, name, changed, before, after, onCancel, onSave }: { tf: TFResource; name: string; changed: string[]; before: Obj; after: Obj; onCancel: () => void; onSave: () => void }) {
  const d = drift(tf, changed, after, before);
  const hcl = hclDiff(d.drift);
  const fields = d.drift.map((x) => x.attribute);
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(hcl.keep.join("\n"));
      notify("Copied the HCL.");
    } catch {
      notify("The browser didn't allow copying. Select the lines and copy them instead.", true);
    }
  };
  return (
    <Dialog title={d.drift.length === 1 ? "Save a field Terraform manages?" : "Save fields Terraform manages?"} onClose={onCancel}>
      <p>
        <span className="mono">{name}</span> comes from <span className="mono">{tf.address}</span> in <span className="mono">{tf.dir}</span>.{" "}
        {d.drift.length > 0 && (
          <>
            If the configuration sets {fields.map((f, i) => <span key={f}>{i > 0 && ", "}<span className="mono">{f}</span></span>)}, the next terraform apply sets{" "}
            {d.drift.length === 1 ? "it" : "them"} back
            {d.drift.length === 1 && typeof d.drift[0].from !== "object" && <> to {JSON.stringify(d.drift[0].from)}</>}.
          </>
        )}
      </p>
      {d.drift.length > 0 && (
        <div className="diff">
          <div className="cap">{tf.address}</div>
          {hcl.lines.map((l, i) => (
            <div key={i} className={l.sign === "-" ? "rm" : l.sign === "+" ? "add" : undefined}>
              {l.sign === " " ? "\u00a0" : l.sign}
              {l.text}
            </div>
          ))}
        </div>
      )}
      <div className="acts">
        {d.drift.length > 0 && (
          <button className="btn" onClick={copy}>
            Copy HCL
            <CopyIcon />
          </button>
        )}
        <span className="spacer"></span>
        <button className="btn" onClick={onCancel}>Cancel</button>
        <button className="btn primary" onClick={onSave}>Save anyway</button>
      </div>
    </Dialog>
  );
}
