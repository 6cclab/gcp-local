// Firestore documents: collections, their documents, and one document's
// fields as plain JSON.
// design-studio: local-stack / Console {"screen":"documents"}
// design-studio: local-stack / Console {"screen":"import"}

import { DownloadIcon, FolderIcon, PlusIcon, RefreshCwIcon, UploadIcon } from "lucide-react";
import { useEffect, useState } from "react";
import { gcp, useFetch } from "../api";
import { Input } from "@/components/ui/input";
import { useApp } from "../App";
import { chunks, exportDocs, fromFields, importDocs, importSummary, newDocId, plural, toFields, type FSValue } from "../lib/firestore";
import { Dialog, Link, navigate, notify } from "../ui";
import { Work } from "./Resources";

interface Doc {
  name: string;
  fields?: Record<string, FSValue>;
  updateTime?: string;
}

export function Documents({ database, path }: { database: string; path: string }) {
  const { project, scope } = useApp();
  const root = `/v1/projects/${encodeURIComponent(project)}/databases/${encodeURIComponent(database)}/documents`;
  const name = `projects/${project}/databases/${database}/documents`;
  const segs = path.split("/").filter(Boolean);
  const isDoc = segs.length % 2 === 0 && segs.length > 0;
  const go = (p: string) => navigate({ page: "documents", scope, database, path: p });
  return (
    <Work service="firestore">
      <div className="head">
        <div style={{ minWidth: 0 }}>
          <div className="crumb">{project} / Firestore / {database}</div>
          <h1>{isDoc ? segs[segs.length - 1] : segs.length ? segs[segs.length - 1] : "Collections"}</h1>
          <div className="objpath" style={{ marginTop: 6 }}>
            <a onClick={() => go("")}>documents</a>
            {segs.map((s, i) => (
              <span key={i} style={{ display: "contents" }}>
                <span className="faint">/</span>
                <a onClick={() => go(segs.slice(0, i + 1).join("/"))}>{s}</a>
              </span>
            ))}
          </div>
        </div>
        <div className="spacer"></div>
        <Link to={{ page: "list", scope, service: "firestore", type: "projects.databases", params: {} }} className="btn">Databases</Link>
      </div>
      {isDoc ? <Document root={root} path={path} go={go} /> : <Collection root={root} name={name} path={path} go={go} />}
    </Work>
  );
}

function enc(path: string) {
  return path.split("/").map(encodeURIComponent).join("/");
}

/** The collections at the root, or a collection's documents. */
function Collection({ root, name, path, go }: { root: string; name: string; path: string; go: (p: string) => void }) {
  const [creating, setCreating] = useState(false);
  const [importing, setImporting] = useState(false);
  const [id, setId] = useState("");
  const [body, setBody] = useState("{\n  \n}");
  const cols = useFetch(() => (path ? Promise.resolve([]) : gcp<{ collectionIds?: string[] }>("firestore", `${root}:listCollectionIds`, "POST", {}).then((r) => r.collectionIds ?? [])), [root, path]);
  const docs = useFetch(() => (path ? gcp<{ documents?: Doc[] }>("firestore", `${root}/${enc(path)}?pageSize=300`).then((r) => r.documents ?? []) : Promise.resolve([])), [root, path]);
  const create = async () => {
    try {
      const fields = toFields(JSON.parse(body));
      await gcp("firestore", `${root}/${enc(path)}/${encodeURIComponent(id)}`, "PATCH", { fields });
      setCreating(false);
      notify(`Wrote ${id}.`);
      go(`${path}/${id}`);
    } catch (e) {
      notify((e as Error).message, true);
    }
  };
  return (
    <section className="panel" style={{ flex: 1 }}>
      <div className="ph">
        <h2>{path ? "Documents" : "Collections"}</h2>
        {path && docs.data && <span className="faint mono" style={{ fontSize: 11 }}>{docs.data.length === 300 ? "first 300 documents" : plural(docs.data.length)}</span>}
        <span className="spacer"></span>
        <button className="btn" onClick={() => { cols.reload(); docs.reload(); }} title="Refresh"><RefreshCwIcon /></button>
        {path && (
          <button className="btn" onClick={() => download(root, path).catch((e) => notify((e as Error).message, true))} title="Download this collection's documents as JSON">
            Download JSON
            <DownloadIcon />
          </button>
        )}
        {path && (
          <button className="btn" onClick={() => setImporting(true)}>
            Import JSON
            <UploadIcon />
          </button>
        )}
        {path && (
          <button className="btn primary" onClick={() => setCreating(true)}>
            Add document
            <PlusIcon />
          </button>
        )}
      </div>
      <div className="table scroll">
        {(cols.data ?? []).map((c) => (
          <div key={c} className="tr click" style={{ gridTemplateColumns: "20px 1fr" }} onClick={() => go(c)}>
            <FolderIcon size={14} />
            <span className="mono">{c}</span>
          </div>
        ))}
        {path && !!docs.data?.length && (
          <div className="tr th" style={{ gridTemplateColumns: "minmax(0,180px) minmax(0,1fr) 92px" }}>
            <span>document id</span>
            <span>fields</span>
            <span style={{ textAlign: "right" }}>updated</span>
          </div>
        )}
        {(docs.data ?? []).map((d) => {
          const id = d.name.split("/").pop()!;
          return (
            <div key={d.name} className="tr click" style={{ gridTemplateColumns: "minmax(0,180px) minmax(0,1fr) 92px" }} onClick={() => go(`${path}/${id}`)}>
              <span className="mono ell">{id}</span>
              <span className="mono faint ell">{JSON.stringify(fromFields(d.fields ?? {}))}</span>
              <span className="mono faint" style={{ fontSize: 11, textAlign: "right" }}>{d.updateTime && new Date(d.updateTime).toLocaleTimeString()}</span>
            </div>
          );
        })}
        {!path && cols.data?.length === 0 && <div className="empty">No collections yet. Write a document with a client library, or open a collection by its path.</div>}
        {path && docs.data?.length === 0 && <div className="empty">No documents in {path}. Add one, or import a JSON file.</div>}
        {(cols.error || docs.error) && <div className="empty err">{cols.error || docs.error}</div>}
      </div>
      {!path && <OpenPath go={go} />}
      {importing && <Import root={root} name={name} path={path} onClose={() => setImporting(false)} onDone={() => { setImporting(false); docs.reload(); }} />}
      {creating && (
        <Dialog title={`Add a document to ${path}`} onClose={() => setCreating(false)}>
          <label className="field">
            <span className="label">document id</span>
            <div className="input mono"><input autoFocus value={id} onChange={(e) => setId(e.target.value)} /></div>
          </label>
          <label className="field">
            <span className="label">fields, as JSON</span>
            <textarea className="area" value={body} onChange={(e) => setBody(e.target.value)} spellCheck={false} />
          </label>
          <div className="acts">
            <button className="btn" onClick={() => setCreating(false)}>Cancel</button>
            <button className="btn primary" disabled={!id} onClick={create}>Add document</button>
          </div>
        </Dialog>
      )}
    </section>
  );
}

/** Saves every document in a collection (not its subcollections) as one
 *  JSON file keyed by document ID. */
async function download(root: string, path: string) {
  const all: Doc[] = [];
  let token = "";
  do {
    const r = await gcp<{ documents?: Doc[]; nextPageToken?: string }>("firestore", `${root}/${enc(path)}?pageSize=300${token ? `&pageToken=${encodeURIComponent(token)}` : ""}`);
    all.push(...(r.documents ?? []));
    token = r.nextPageToken ?? "";
  } while (token);
  const url = URL.createObjectURL(new Blob([JSON.stringify(exportDocs(all), null, 2)], { type: "application/json" }));
  const a = document.createElement("a");
  a.href = url;
  a.download = `${path.replaceAll("/", "-")}.json`;
  a.click();
  URL.revokeObjectURL(url);
}

/** Writes the documents in a JSON file to a collection, 500 to a commit
 *  (Firestore's limit). Each commit is all or nothing. */
function Import({ root, name, path, onClose, onDone }: { root: string; name: string; path: string; onClose: () => void; onDone: () => void }) {
  const [parsed, setParsed] = useState<{ docs: [string, Record<string, unknown>][]; summary: string } | { error: string } | null>(null);
  const [busy, setBusy] = useState(false);
  const choose = async (f: File | null) => {
    setParsed(null);
    if (!f) return;
    try {
      const json = JSON.parse(await f.text());
      const docs = importDocs(json, () => newDocId());
      setParsed({ docs, summary: importSummary(json, docs) });
    } catch (e) {
      setParsed({ error: `${f.name} can't be imported: ${(e as Error).message}` });
    }
  };
  const docs = parsed && "docs" in parsed ? parsed.docs : null;
  const run = async () => {
    if (!docs) return;
    setBusy(true);
    let done = 0;
    try {
      for (const batch of chunks(docs, 500)) {
        const writes = batch.map(([id, fields]) => ({ update: { name: `${name}/${path}/${id}`, fields: toFields(fields) } }));
        await gcp("firestore", `${root}:commit`, "POST", { writes });
        done += batch.length;
      }
      notify(`Imported ${plural(done)} into ${path}.`);
      onDone();
    } catch (e) {
      notify(done ? `Imported ${done} of ${plural(docs.length)}, then: ${(e as Error).message}` : (e as Error).message, true);
      if (done) onDone();
    } finally {
      setBusy(false);
    }
  };
  return (
    <Dialog title={`Import documents into ${path}`} onClose={onClose}>
      <p>Choose a JSON file with an object keyed by document ID, or an array of documents to give new IDs.</p>
      <label className="field">
        <span className="label">JSON file</span>
        <Input type="file" accept=".json,application/json" aria-label="JSON file to import" onChange={(e) => choose(e.target.files?.[0] ?? null)} />
      </label>
      {parsed && "error" in parsed && <p className="err">{parsed.error}</p>}
      {parsed && "docs" in parsed && (
        <div style={{ display: "flex", gap: 10, alignItems: "center" }}>
          <span className="chip ok">{plural(parsed.docs.length)}</span>
          <span className="faint">{parsed.summary}</span>
        </div>
      )}
      <p className="faint">A document with the same ID is replaced. Timestamps and references import as strings.</p>
      <div className="acts">
        <button className="btn" onClick={onClose}>Cancel</button>
        <button className="btn primary" disabled={!docs || busy} onClick={run}>{busy ? "Importing…" : docs ? `Import ${plural(docs.length)}` : "Import"}</button>
      </div>
    </Dialog>
  );
}

function OpenPath({ go }: { go: (p: string) => void }) {
  const [p, setP] = useState("");
  return (
    <div className="foot">
      <div className="input mono" style={{ flex: 1 }}>
        <input value={p} onChange={(e) => setP(e.target.value)} placeholder="orders or orders/1041/items" onKeyDown={(e) => e.key === "Enter" && p && go(p.replace(/^\/+|\/+$/g, ""))} aria-label="Collection or document path" />
      </div>
      <button className="btn" disabled={!p} onClick={() => go(p.replace(/^\/+|\/+$/g, ""))}>Open</button>
    </div>
  );
}

/** One document: its fields as JSON, saved whole; its subcollections. */
function Document({ root, path, go }: { root: string; path: string; go: (p: string) => void }) {
  const doc = useFetch(() => gcp<Doc>("firestore", `${root}/${enc(path)}`), [root, path]);
  const subs = useFetch(() => gcp<{ collectionIds?: string[] }>("firestore", `${root}/${enc(path)}:listCollectionIds`, "POST", {}).then((r) => r.collectionIds ?? []), [root, path]);
  const start = doc.data ? JSON.stringify(fromFields(doc.data.fields ?? {}), null, 2) : "";
  const [text, setText] = useState("");
  const [confirm, setConfirm] = useState(false);
  useEffect(() => setText(start), [start]);
  let error = "";
  try {
    if (text) JSON.parse(text);
  } catch (e) {
    error = (e as Error).message;
  }
  const save = async () => {
    try {
      await gcp("firestore", `${root}/${enc(path)}`, "PATCH", { fields: toFields(JSON.parse(text)) });
      notify("Saved.");
      doc.reload();
    } catch (e) {
      notify((e as Error).message, true);
    }
  };
  const del = async () => {
    setConfirm(false);
    try {
      await gcp("firestore", `${root}/${enc(path)}`, "DELETE");
      notify(`Deleted ${path}.`);
      go(path.split("/").slice(0, -1).join("/"));
    } catch (e) {
      notify((e as Error).message, true);
    }
  };
  return (
    <div className="ed">
      <section className="panel">
        <div className="ph">
          <h2>Fields</h2>
          <span className="meta">{doc.data?.updateTime && `updated ${new Date(doc.data.updateTime).toLocaleString()}`}</span>
        </div>
        {doc.error ? (
          <div className="empty err">{doc.error}</div>
        ) : (
          <textarea className="area" aria-label="Document fields as JSON" style={{ flex: 1, borderRadius: 0, boxShadow: "none" }} value={text} onChange={(e) => setText(e.target.value)} spellCheck={false} />
        )}
        <div className="foot">
          {error ? <span className="chip bad">invalid JSON</span> : <span className="chip ok">valid</span>}
          <span className="faint mono ell" style={{ fontSize: 11 }}>{error || "Whole numbers are saved as integers, others as doubles."}</span>
          <span className="spacer"></span>
          <button className="btn danger" onClick={() => setConfirm(true)}>Delete</button>
          <button className="btn" disabled={text === start} onClick={() => setText(start)}>Revert</button>
          <button className="btn primary" disabled={!!error || text === start} onClick={save}>Save</button>
        </div>
      </section>
      <section className="panel">
        <div className="ph"><h2>Subcollections</h2></div>
        {(subs.data ?? []).map((c) => (
          <div key={c} className="tr click" style={{ gridTemplateColumns: "20px 1fr" }} onClick={() => go(`${path}/${c}`)}>
            <FolderIcon size={14} />
            <span className="mono">{c}</span>
          </div>
        ))}
        {subs.data?.length === 0 && <div className="empty">No subcollections.</div>}
      </section>
      {confirm && (
        <Dialog title={`Delete ${path.split("/").pop()}?`} onClose={() => setConfirm(false)}>
          <p>This deletes the document <span className="mono">{path}</span>. Its subcollections stay. It can't be undone.</p>
          <div className="acts">
            <button className="btn" onClick={() => setConfirm(false)}>Cancel</button>
            <button className="btn danger" onClick={del}>Delete</button>
          </div>
        </Dialog>
      )}
    </div>
  );
}
