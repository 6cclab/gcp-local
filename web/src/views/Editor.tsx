// design-studio: local-stack / Console {"screen":"editor"}
// design-studio: local-stack / Console {"screen":"aws-editor"}
// The generic editor: a resource as JSON, checked against the catalog's
// schema, with each field's docs beside it; and the warning before saving
// what Terraform manages.

import { useMemo, useRef, useState } from "react";
import { useApp } from "../App";
import type { Type } from "../lib/catalog";
import { changedFields, changedLines, fieldAtLine, fieldDocs, tokens, validate, type Obj } from "../lib/edit";
import { drift, hclDiff, type TFResource } from "../lib/terraform";
import { Dialog, Icon, useToast } from "../ui";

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
  const toast = useToast();
  const startText = useMemo(() => JSON.stringify(props.original, null, 2), [props.original]);
  const [text, setText] = useState(startText);
  const [line, setLine] = useState(0);
  const [busy, setBusy] = useState(false);

  let parsed: Obj | null = null;
  let parseError = "";
  try {
    const v = JSON.parse(text);
    if (typeof v === "object" && v !== null && !Array.isArray(v)) parsed = v;
    else parseError = "The resource has to be a JSON object.";
  } catch (e) {
    parseError = (e as Error).message;
  }
  const problems = parsed ? validate(catalog, props.service, props.schemaName, parsed, props.original) : [];
  const changed = parsed ? changedFields(props.original, parsed) : [];
  const docs = fieldDocs(catalog, props.service, props.schemaName);
  const current = fieldAtLine(text, line);
  const isNew = props.saveLabel === "Create";

  const save = async (after: Obj) => {
    setBusy(true);
    try {
      await props.onSave(after);
    } catch (e) {
      toast((e as Error).message, true);
    } finally {
      setBusy(false);
    }
  };
  const status = parseError ? (
    <span className="chip bad">invalid JSON</span>
  ) : problems.length ? (
    <span className="chip warn">{problems.length === 1 ? "1 problem" : `${problems.length} problems`}</span>
  ) : (
    <span className="chip ok">valid</span>
  );
  const summary = parseError || problems[0]?.message || (changed.length ? `${changed.join(", ")} changed` : isNew ? "" : "no changes");

  return (
    <div className="ed">
      <section className="panel">
        <div className="ph">
          <h2>{props.title}</h2>
          <span className="meta">{props.schemaName}</span>
        </div>
        <CodeArea
          label={`${props.title} as JSON`}
          text={text}
          start={startText}
          onChange={setText}
          onLine={setLine}
          onSaveKey={() => parsed && !problems.length && !props.blocked && save(parsed)}
        />
        <div className="foot">
          {status}
          <span className="faint mono ell" style={{ fontSize: 11 }}>{props.blocked || summary}</span>
          <span className="spacer"></span>
          <button className="btn" disabled={text === startText} onClick={() => setText(startText)}>Revert</button>
          <button className="btn primary" disabled={!parsed || problems.length > 0 || busy || !!props.blocked || (!isNew && changed.length === 0)} onClick={() => parsed && save(parsed)}>
            {props.saveLabel ?? "Save"}
          </button>
        </div>
      </section>
      <section className="panel">
        <div className="ph">
          <h2>Fields</h2>
          <span className="meta">{props.schemaName}</span>
        </div>
        <div className="scroll">
          {[...docs].sort((a, b) => Number(b.name === current) - Number(a.name === current)).map((d) => (
            <div key={d.name} className={"doc" + (d.name === current ? " on" : "")}>
              <div className="row1">
                <span>{d.name}</span>
                <span className="ty">{d.type}</span>
              </div>
              {d.doc && <p>{d.doc.length > 280 ? d.doc.slice(0, 277) + "…" : d.doc}</p>}
            </div>
          ))}
          {docs.length === 0 && <div className="empty">The API's docs don't describe this resource's fields.</div>}
        </div>
      </section>
    </div>
  );
}

/** JSON in a text area over its highlighted copy, with line numbers, the
 *  changed lines marked against start, Tab for two spaces and ⌘S to save. */
export function CodeArea({ label, text, start, onChange, onLine, onSaveKey }: { label: string; text: string; start: string; onChange: (t: string) => void; onLine?: (n: number) => void; onSaveKey?: () => void }) {
  const [line, setLine] = useState(0);
  const area = useRef<HTMLTextAreaElement>(null);
  const lines = text.split("\n");
  const marks = changedLines(start, text);
  const onCursor = () => {
    const el = area.current;
    if (!el) return;
    const n = el.value.slice(0, el.selectionStart).split("\n").length - 1;
    setLine(n);
    onLine?.(n);
  };
  return (
        <div className="code">
          <div className="layer" style={{ height: lines.length * 22 + 20 }}>
            {[...marks].map((n) => (
              <div key={n} className="bgl" style={{ top: 10 + n * 22 }}></div>
            ))}
            <div className="bgl cur" style={{ top: 10 + line * 22 }}></div>
            <div className="gut">
              {lines.map((_, i) => (
                <div key={i} className={marks.has(i) ? "chg" : ""}>{marks.has(i) ? "+" : i + 1}</div>
              ))}
            </div>
            <pre aria-hidden="true">
              {lines.map((l, i) => (
                <div key={i}>
                  {tokens(l).map((t, j) => (
                    <span key={j} className={t.c}>{t.t}</span>
                  ))}
                </div>
              ))}
            </pre>
            <textarea
              ref={area}
              aria-label={label}
              spellCheck={false}
              value={text}
              onChange={(e) => {
                onChange(e.target.value);
                onCursor();
              }}
              onKeyUp={onCursor}
              onClick={onCursor}
              onKeyDown={(e) => {
                if (e.key === "Tab") {
                  e.preventDefault();
                  const el = e.currentTarget;
                  const s = el.selectionStart;
                  onChange(text.slice(0, s) + "  " + text.slice(el.selectionEnd));
                  requestAnimationFrame(() => el.setSelectionRange(s + 2, s + 2));
                }
                if ((e.metaKey || e.ctrlKey) && e.key === "s") {
                  e.preventDefault();
                  onSaveKey?.();
                }
              }}
            />
          </div>
        </div>
  );
}

// design-studio: local-stack / Console {"screen":"drift"}
// design-studio: local-stack / Console {"screen":"aws-drift"}
/** Before saving a resource Terraform manages: what the next apply puts
 *  back, and the HCL change that would keep the edit. */
export function DriftDialog({ tf, name, changed, before, after, onCancel, onSave }: { tf: TFResource; name: string; changed: string[]; before: Obj; after: Obj; onCancel: () => void; onSave: () => void }) {
  const toast = useToast();
  const d = drift(tf, changed, after, before);
  const hcl = hclDiff(d.drift);
  const fields = d.drift.map((x) => x.attribute);
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(hcl.keep.join("\n"));
      toast("Copied the HCL.");
    } catch {
      toast("The browser didn't allow copying. Select the lines and copy them instead.", true);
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
            <Icon name="copy" />
          </button>
        )}
        <span className="spacer"></span>
        <button className="btn" onClick={onCancel}>Cancel</button>
        <button className="btn primary" onClick={onSave}>Save anyway</button>
      </div>
    </Dialog>
  );
}
