// Firestore documents: collections, their documents, and one document's
// fields as plain JSON.
// design-studio: local-stack / Console {"screen":"documents"}
// design-studio: local-stack / Console {"screen":"import"}

import { DownloadIcon, FolderIcon, PlusIcon, RefreshCwIcon, UploadIcon } from "lucide-react";
import { useState } from "react";
import { gcp, useFetch } from "../api";
import { JsonField } from "@/components/code-editor";
import { AppDialog, ConfirmDialog } from "@/components/dialogs";
import { ImportJsonDialog } from "@/components/import-json-dialog";
import { JsonEditPanel } from "@/components/json-edit-panel";
import { PageHeader } from "@/components/page";
import { PathBreadcrumb } from "@/components/path-breadcrumb";
import { Button, buttonVariants } from "@/components/ui/button";
import { Field, FieldGroup, FieldLabel } from "@/components/ui/field";
import { Card, CardAction, CardContent, CardFooter, CardHeader, CardTitle } from "@/components/ui/card";
import { Empty } from "@/components/ui/empty";
import { Input } from "@/components/ui/input";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { saveFile } from "@/lib/download";
import { useApp } from "../App";
import { chunks, exportDocs, fromFields, importDocs, importSummary, newDocId, plural, toFields, type FSValue } from "../lib/firestore";
import { Link, navigate, notify } from "../ui";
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
      <PageHeader
        crumb={`${project} / Firestore / ${database}`}
        title={segs.length ? segs[segs.length - 1] : "Collections"}
        below={<PathBreadcrumb root="documents" segments={segs} onPick={(n) => go(segs.slice(0, n).join("/"))} />}
        actions={<Link to={{ page: "list", scope, service: "firestore", type: "projects.databases", params: {} }} className={buttonVariants()}>Databases</Link>}
      />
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
    <Card className="flex-1">
      <CardHeader>
        <CardTitle>{path ? "Documents" : "Collections"}</CardTitle>
        {path && docs.data && <span className="font-mono text-xs text-faint">{docs.data.length === 300 ? "first 300 documents" : plural(docs.data.length)}</span>}
        <CardAction>
          <Button onClick={() => { cols.reload(); docs.reload(); }} title="Refresh"><RefreshCwIcon /></Button>
          {path && (
            <Button onClick={() => download(root, path).catch((e) => notify((e as Error).message, true))} title="Download this collection's documents as JSON">
              Download JSON
              <DownloadIcon data-icon="inline-end" />
            </Button>
          )}
          {path && (
            <Button onClick={() => setImporting(true)}>
              Import JSON
              <UploadIcon data-icon="inline-end" />
            </Button>
          )}
          {path && (
            <Button variant="default" onClick={() => setCreating(true)}>
              Add document
              <PlusIcon data-icon="inline-end" />
            </Button>
          )}
        </CardAction>
      </CardHeader>
      <CardContent>
        {!!cols.data?.length && (
          <Table aria-label="Collections">
            <colgroup>
              <col className="w-[42px]" />
              <col />
            </colgroup>
            <TableBody>
              {cols.data.map((c) => (
                <TableRow key={c} className="cursor-pointer hover:bg-accent" onClick={() => go(c)}>
                  <TableCell><FolderIcon className="size-3.5" /></TableCell>
                  <TableCell className="font-mono">{c}</TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
        {path && !!docs.data?.length && (
          <Table aria-label={`Documents in ${path}`}>
            <colgroup>
              <col className="w-[202px]" />
              <col />
              <col className="w-[114px]" />
            </colgroup>
            <TableHeader>
              <TableRow className="h-[34px]">
                <TableHead>document id</TableHead>
                <TableHead>fields</TableHead>
                <TableHead className="text-right">updated</TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {docs.data.map((d) => {
                const id = d.name.split("/").pop()!;
                return (
                  <TableRow key={d.name} className="cursor-pointer hover:bg-accent" onClick={() => go(`${path}/${id}`)}>
                    <TableCell className="font-mono">{id}</TableCell>
                    <TableCell className="font-mono text-faint">{JSON.stringify(fromFields(d.fields ?? {}))}</TableCell>
                    <TableCell className="text-right font-mono text-xs text-faint">{d.updateTime && new Date(d.updateTime).toLocaleTimeString()}</TableCell>
                  </TableRow>
                );
              })}
            </TableBody>
          </Table>
        )}
        {!path && cols.data?.length === 0 && <Empty>No collections yet. Write a document with a client library, or open a collection by its path.</Empty>}
        {path && docs.data?.length === 0 && <Empty>No documents in {path}. Add one, or import a JSON file.</Empty>}
        {(cols.error || docs.error) && <Empty tone="error">{cols.error || docs.error}</Empty>}
      </CardContent>
      {!path && <OpenPath go={go} />}
      {importing && <Import root={root} name={name} path={path} onClose={() => setImporting(false)} onDone={() => { setImporting(false); docs.reload(); }} />}
      {creating && (
        <AppDialog
          title={`Add a document to ${path}`}
          onClose={() => setCreating(false)}
          actions={
            <>
              <Button onClick={() => setCreating(false)}>Cancel</Button>
              <Button variant="default" disabled={!id} onClick={create}>
                Add document
              </Button>
            </>
          }
        >
          <FieldGroup>
            <Field>
              <FieldLabel htmlFor="new-document-id">document id</FieldLabel>
              <Input id="new-document-id" className="font-mono" autoFocus value={id} onChange={(e) => setId(e.target.value)} />
            </Field>
            <Field>
              <FieldLabel>fields, as JSON</FieldLabel>
              <JsonField label="fields, as JSON" value={body} onChange={setBody} parseErrors />
            </Field>
          </FieldGroup>
        </AppDialog>
      )}
    </Card>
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
  saveFile(JSON.stringify(exportDocs(all), null, 2), `${path.replaceAll("/", "-")}.json`);
}

/** Writes the documents in a JSON file to a collection, 500 to a commit
 *  (Firestore's limit). Each commit is all or nothing. */
function Import({ root, name, path, onClose, onDone }: { root: string; name: string; path: string; onClose: () => void; onDone: () => void }) {
  const run = async (docs: [string, Record<string, unknown>][]) => {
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
    }
  };
  return (
    <ImportJsonDialog
      title={`Import documents into ${path}`}
      description="Choose a JSON file with an object keyed by document ID, or an array of documents to give new IDs."
      note="A document with the same ID is replaced. Timestamps and references import as strings."
      parse={(json) => {
        const docs = importDocs(json, () => newDocId());
        return { data: docs, count: plural(docs.length), summary: importSummary(json, docs) };
      }}
      run={run}
      onClose={onClose}
    />
  );
}

function OpenPath({ go }: { go: (p: string) => void }) {
  const [p, setP] = useState("");
  return (
    <CardFooter>
      <Input className="flex-1 font-mono" value={p} onChange={(e) => setP(e.target.value)} placeholder="orders or orders/1041/items" onKeyDown={(e) => e.key === "Enter" && p && go(p.replace(/^\/+|\/+$/g, ""))} aria-label="Collection or document path" />
      <Button disabled={!p} onClick={() => go(p.replace(/^\/+|\/+$/g, ""))}>Open</Button>
    </CardFooter>
  );
}

/** One document: its fields as JSON, saved whole; its subcollections. */
function Document({ root, path, go }: { root: string; path: string; go: (p: string) => void }) {
  const doc = useFetch(() => gcp<Doc>("firestore", `${root}/${enc(path)}`), [root, path]);
  const subs = useFetch(() => gcp<{ collectionIds?: string[] }>("firestore", `${root}/${enc(path)}:listCollectionIds`, "POST", {}).then((r) => r.collectionIds ?? []), [root, path]);
  const [confirm, setConfirm] = useState(false);
  const save = async (value: unknown) => {
    await gcp("firestore", `${root}/${enc(path)}`, "PATCH", { fields: toFields(value as Record<string, unknown>) });
    notify("Saved.");
    doc.reload();
  };
  const updated = doc.data?.updateTime && `updated ${new Date(doc.data.updateTime).toLocaleString()}`;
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
    <div className="grid min-h-0 flex-1 grid-cols-[minmax(0,1fr)_360px] gap-3">
      {doc.data ? (
        <JsonEditPanel
          title="Fields"
          meta={updated}
          label="Document fields as JSON"
          start={JSON.stringify(fromFields(doc.data.fields ?? {}), null, 2)}
          object
          note="Whole numbers are saved as integers, others as doubles."
          onSave={save}
          onDelete={() => setConfirm(true)}
        />
      ) : (
        <Card>
          <CardHeader>
            <CardTitle>Fields</CardTitle>
          </CardHeader>
          {doc.error ? <Empty tone="error">{doc.error}</Empty> : <Empty>Loading…</Empty>}
        </Card>
      )}
      <Card>
        <CardHeader>
          <CardTitle>Subcollections</CardTitle>
        </CardHeader>
        <CardContent>
          {!!subs.data?.length && (
            <Table aria-label="Subcollections">
              <colgroup>
                <col className="w-[42px]" />
                <col />
              </colgroup>
              <TableBody>
                {subs.data.map((c) => (
                  <TableRow key={c} className="cursor-pointer hover:bg-accent" onClick={() => go(`${path}/${c}`)}>
                    <TableCell><FolderIcon className="size-3.5" /></TableCell>
                    <TableCell className="font-mono">{c}</TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
          {subs.data?.length === 0 && <Empty>No subcollections.</Empty>}
        </CardContent>
      </Card>
      {confirm && (
        <ConfirmDialog title={`Delete ${path.split("/").pop()}?`} onConfirm={del} onClose={() => setConfirm(false)}>
          This deletes the document <span className="font-mono">{path}</span>. Its subcollections stay. It can't be undone.
        </ConfirmDialog>
      )}
    </div>
  );
}
