// Realtime Database data: a node's children, and one child as JSON in the
// editor. The console reaches the emulator as its owner, so the database's
// security rules don't apply to these reads and writes.
// design-studio: local-stack / Console {"screen":"realtime"}

import { ChevronRightIcon, DownloadIcon, FileIcon, FolderIcon, RefreshCwIcon, UploadIcon } from "lucide-react";
import { useState } from "react";
import { gcp, useFetch } from "../api";
import { JsonViewer } from "@/components/code-editor";
import { JsonEditPanel } from "@/components/json-edit-panel";
import { Card, CardHeader, CardTitle } from "@/components/ui/card";
import { Empty } from "@/components/ui/empty";
import { Input } from "@/components/ui/input";
import { useApp } from "../App";
import { children, downloadName, importChildren, join, keys, nodePath } from "../lib/rtdb";
import { Dialog, navigate, notify } from "../ui";
import { Work } from "./Resources";

/** How many children a node lists. */
const limit = 300;

export function Realtime({ instance, path, keyName }: { instance: string; path: string; keyName: string }) {
  const { project, scope } = useApp();
  const ns = instance || project;
  const segs = path.split("/").filter(Boolean);
  const go = (p: string, key = "") => navigate({ page: "realtime", scope, instance, path: p, key });
  const [importing, setImporting] = useState(false);
  const [rules, setRules] = useState(false);
  // One more than the limit, to know whether there are more.
  const node = useFetch(() => gcp<unknown>("database", nodePath(ns, path, { orderBy: '"$key"', limitToFirst: String(limit + 1) })), [ns, path]);
  const all = children(node.data);
  const rows = all.slice(0, limit);
  return (
    <Work service="database">
      <div className="head">
        <div style={{ minWidth: 0 }}>
          <div className="crumb">{project} / Realtime Database / {ns}</div>
          <h1>{segs.length ? segs[segs.length - 1] : ns}</h1>
          <div className="objpath" style={{ marginTop: 6 }}>
            <a onClick={() => go("")}>root</a>
            {segs.map((s, i) => (
              <span key={i} style={{ display: "contents" }}>
                <span className="faint">/</span>
                <a onClick={() => go(segs.slice(0, i + 1).join("/"))}>{s}</a>
              </span>
            ))}
          </div>
        </div>
        <div className="spacer"></div>
        <button className="btn" onClick={() => setRules(true)}>
          Rules
        </button>
      </div>
      <div className="rt">
        <section className="panel rtkids">
          <div className="ph">
            <h2>Children</h2>
            {node.data !== undefined && <span className="faint mono" style={{ fontSize: 11 }}>{all.length > limit ? `first ${limit} keys` : keys(rows.length)}</span>}
            <span className="spacer"></span>
            <button className="btn" onClick={node.reload} title="Refresh"><RefreshCwIcon /></button>
            <button className="btn" onClick={() => download(ns, path).catch((e) => notify((e as Error).message, true))} title="Download this node and everything under it as JSON">
              Download JSON
              <DownloadIcon />
            </button>
            <button className="btn" onClick={() => setImporting(true)}>
              Import JSON
              <UploadIcon />
            </button>
          </div>
          <div className="table scroll">
            {rows.map((c) => (
              <div key={c.key} className={"tr click" + (c.key === keyName ? " sel" : "")} onClick={() => go(path, c.key)}>
                {c.count === null ? <FileIcon size={14} /> : <FolderIcon size={14} />}
                <span className="mono ell">{c.key}</span>
                <span className="mono faint ell">{c.preview}</span>
                {c.count === null ? (
                  <span className="n">value</span>
                ) : (
                  <button className="btn iconbtn" title={`Open ${join(path, c.key)}`} aria-label={`Open ${join(path, c.key)}`} onClick={(e) => { e.stopPropagation(); go(join(path, c.key)); }}>
                    {keys(c.count)}
                    <ChevronRightIcon />
                  </button>
                )}
              </div>
            ))}
            {node.data !== undefined && rows.length === 0 && <div className="empty">No data at /{path}. Import a JSON file, or write with a client.</div>}
            {node.error && <div className="empty err">{node.error}</div>}
          </div>
        </section>
        {keyName ? (
          <Value key={join(path, keyName)} ns={ns} path={join(path, keyName)} onChange={node.reload} onDeleted={() => { node.reload(); go(path); }} />
        ) : (
          <section className="panel">
            <div className="empty">Pick a key to see its value.</div>
          </section>
        )}
      </div>
      {rules && <Rules ns={ns} onClose={() => setRules(false)} />}
      {importing && <Import ns={ns} path={path} onClose={() => setImporting(false)} onDone={() => { setImporting(false); node.reload(); }} />}
    </Work>
  );
}

/** One child's value as JSON, saved whole. */
function Value({ ns, path, onChange, onDeleted }: { ns: string; path: string; onChange: () => void; onDeleted: () => void }) {
  const value = useFetch(() => gcp<unknown>("database", nodePath(ns, path)), [ns, path]);
  const [confirm, setConfirm] = useState(false);
  const n = value.data && typeof value.data === "object" ? Object.keys(value.data).length : null;
  const save = async (_: unknown, text: string) => {
    await gcp("database", nodePath(ns, path), "PUT", text, { "Content-Type": "application/json" });
    notify(`Saved ${path}.`);
    value.reload();
    onChange();
  };
  const del = async () => {
    setConfirm(false);
    try {
      await gcp("database", nodePath(ns, path), "DELETE");
      notify(`Deleted ${path}.`);
      onDeleted();
    } catch (e) {
      notify((e as Error).message, true);
    }
  };
  return (
    <>
      {value.data === undefined ? (
        <Card>
          <CardHeader>
            <CardTitle>{path}</CardTitle>
          </CardHeader>
          {value.error ? <Empty tone="error">{value.error}</Empty> : <Empty>Loading…</Empty>}
        </Card>
      ) : (
        <JsonEditPanel
          title={path}
          meta={n !== null && keys(n)}
          label={`${path} as JSON`}
          start={JSON.stringify(value.data, null, 2)}
          note="Console writes skip your rules."
          onSave={save}
          onDelete={() => setConfirm(true)}
        />
      )}
      {confirm && (
        <Dialog title={`Delete ${path.split("/").pop()}?`} onClose={() => setConfirm(false)}>
          <p>This deletes <span className="mono">/{path}</span> and everything under it. It can't be undone.</p>
          <div className="acts">
            <button className="btn" onClick={() => setConfirm(false)}>Cancel</button>
            <button className="btn danger" onClick={del}>Delete</button>
          </div>
        </Dialog>
      )}
    </>
  );
}

/** Saves a node and everything under it as one JSON file. */
async function download(ns: string, path: string) {
  const data = await gcp<unknown>("database", nodePath(ns, path));
  const url = URL.createObjectURL(new Blob([JSON.stringify(data ?? {}, null, 2)], { type: "application/json" }));
  const a = document.createElement("a");
  a.href = url;
  a.download = downloadName(ns, path);
  a.click();
  URL.revokeObjectURL(url);
}

/** Writes a JSON file's keys as children of a node, in one update: each
 *  replaces the child of the same key, and the others stay. */
function Import({ ns, path, onClose, onDone }: { ns: string; path: string; onClose: () => void; onDone: () => void }) {
  const [parsed, setParsed] = useState<{ data: Record<string, unknown> } | { error: string } | null>(null);
  const [busy, setBusy] = useState(false);
  const where = "/" + path;
  const choose = async (f: File | null) => {
    setParsed(null);
    if (!f) return;
    try {
      setParsed({ data: importChildren(JSON.parse(await f.text())) });
    } catch (e) {
      setParsed({ error: `${f.name} can't be imported: ${(e as Error).message}` });
    }
  };
  const data = parsed && "data" in parsed ? parsed.data : null;
  const names = data ? Object.keys(data).sort() : [];
  const run = async () => {
    if (!data) return;
    setBusy(true);
    try {
      await gcp("database", nodePath(ns, path), "PATCH", data);
      notify(`Imported ${keys(names.length)} into ${where}.`);
      onDone();
    } catch (e) {
      notify((e as Error).message, true);
    } finally {
      setBusy(false);
    }
  };
  return (
    <Dialog title={`Import JSON into ${where}`} onClose={onClose}>
      <p>Choose a JSON file with an object: each of its keys becomes a child of {where}.</p>
      <label className="field">
        <span className="label">JSON file</span>
        <Input type="file" accept=".json,application/json" aria-label="JSON file to import" onChange={(e) => choose(e.target.files?.[0] ?? null)} />
      </label>
      {parsed && "error" in parsed && <p className="err">{parsed.error}</p>}
      {data && (
        <div style={{ display: "flex", gap: 10, alignItems: "center", minWidth: 0 }}>
          <span className="chip ok">{keys(names.length)}</span>
          <span className="faint ell">{names.length > 1 ? `${names[0]} to ${names[names.length - 1]}` : names[0]}</span>
        </div>
      )}
      <p className="faint">A key that's already here is replaced, with everything under it. Other keys stay.</p>
      <div className="acts">
        <button className="btn" onClick={onClose}>Cancel</button>
        <button className="btn primary" disabled={!data || busy} onClick={run}>{busy ? "Importing…" : data ? `Import ${keys(names.length)}` : "Import"}</button>
      </div>
    </Dialog>
  );
}

// design-studio: local-stack / Console {"screen":"rtdb-rules"}
/** The security rules the emulator holds for a database: what clients and
 *  SDKs are checked against. The console reaches it as owner, so they don't
 *  apply to its own reads and writes. */
function Rules({ ns, onClose }: { ns: string; onClose: () => void }) {
  const rules = useFetch(() => gcp<unknown>("database", nodePath(ns, ".settings/rules")), [ns]);
  return (
    <Dialog title={`Rules for ${ns}`} onClose={onClose}>
      <p>Clients and SDKs follow these rules. The console's reads and writes skip them.</p>
      {rules.error ? (
        <p className="err">{rules.error}</p>
      ) : rules.data === undefined ? (
        <p className="faint">Loading…</p>
      ) : (
        <JsonViewer value={rules.data} label="Rules as JSON" className="max-h-[420px] rounded-lg border bg-background" />
      )}
      <div className="acts">
        <button className="btn" onClick={onClose}>Close</button>
      </div>
    </Dialog>
  );
}
