// Realtime Database data: a node's children, and one child as JSON in the
// editor. The console reaches the emulator as its owner, so the database's
// security rules don't apply to these reads and writes.
// design-studio: local-stack / Console {"screen":"realtime"}

import { ChevronRightIcon, DownloadIcon, FileIcon, FolderIcon, RefreshCwIcon, UploadIcon } from "lucide-react";
import { useState } from "react";
import { gcp, useFetch } from "../api";
import { JsonViewer } from "@/components/code-editor";
import { AppDialog, ConfirmDialog } from "@/components/dialogs";
import { ImportJsonDialog } from "@/components/import-json-dialog";
import { JsonEditPanel } from "@/components/json-edit-panel";
import { PageHeader } from "@/components/page";
import { PathBreadcrumb } from "@/components/path-breadcrumb";
import { Button } from "@/components/ui/button";
import { Card, CardAction, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Empty } from "@/components/ui/empty";
import { Table, TableBody, TableCell, TableRow } from "@/components/ui/table";
import { saveFile } from "@/lib/download";
import { useApp } from "../App";
import { children, downloadName, importChildren, join, keys, nodePath } from "../lib/rtdb";
import { navigate, notify } from "../ui";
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
      <PageHeader
        crumb={`${project} / Realtime Database / ${ns}`}
        title={segs.length ? segs[segs.length - 1] : ns}
        below={<PathBreadcrumb root="root" segments={segs} onPick={(n) => go(segs.slice(0, n).join("/"))} />}
        actions={<Button onClick={() => setRules(true)}>Rules</Button>}
      />
      <div className="grid min-h-0 flex-1 grid-cols-[minmax(0,1fr)_minmax(0,1fr)] gap-3">
        <Card aria-label="Children">
          <CardHeader>
            <CardTitle>Children</CardTitle>
            {node.data !== undefined && <span className="font-mono text-xs text-faint">{all.length > limit ? `first ${limit} keys` : keys(rows.length)}</span>}
            <CardAction>
              <Button onClick={node.reload} title="Refresh"><RefreshCwIcon /></Button>
              <Button onClick={() => download(ns, path).catch((e) => notify((e as Error).message, true))} title="Download this node and everything under it as JSON">
                Download JSON
                <DownloadIcon data-icon="inline-end" />
              </Button>
              <Button onClick={() => setImporting(true)}>
                Import JSON
                <UploadIcon data-icon="inline-end" />
              </Button>
            </CardAction>
          </CardHeader>
          <CardContent>
            {rows.length > 0 && (
              <Table aria-label="Keys">
                <colgroup>
                  <col className="w-[40px]" />
                  <col className="w-[142px]" />
                  <col />
                  <col className="w-[120px]" />
                </colgroup>
                <TableBody>
                  {rows.map((c) => (
                    <TableRow key={c.key} className="h-11 cursor-pointer hover:bg-accent" data-state={c.key === keyName ? "selected" : undefined} onClick={() => go(path, c.key)}>
                      <TableCell>{c.count === null ? <FileIcon className="size-3.5 text-faint" /> : <FolderIcon className="size-3.5 text-faint" />}</TableCell>
                      <TableCell className="font-mono">{c.key}</TableCell>
                      <TableCell className="font-mono text-faint">{c.preview}</TableCell>
                      <TableCell className="text-right">
                        {c.count === null ? (
                          <span className="font-mono text-xs text-faint">value</span>
                        ) : (
                          <Button size="sm" className="pr-1.5" title={`Open ${join(path, c.key)}`} aria-label={`Open ${join(path, c.key)}`} onClick={(e) => { e.stopPropagation(); go(join(path, c.key)); }}>
                            {keys(c.count)}
                            <ChevronRightIcon data-icon="inline-end" />
                          </Button>
                        )}
                      </TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            )}
            {node.data !== undefined && rows.length === 0 && <Empty>No data at /{path}. Import a JSON file, or write with a client.</Empty>}
            {node.error && <Empty tone="error">{node.error}</Empty>}
          </CardContent>
        </Card>
        {keyName ? (
          <Value key={join(path, keyName)} ns={ns} path={join(path, keyName)} onChange={node.reload} onDeleted={() => { node.reload(); go(path); }} />
        ) : (
          <Card>
            <Empty>Pick a key to see its value.</Empty>
          </Card>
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
        <ConfirmDialog title={`Delete ${path.split("/").pop()}?`} onConfirm={del} onClose={() => setConfirm(false)}>
          This deletes <span className="font-mono">/{path}</span> and everything under it. It can't be undone.
        </ConfirmDialog>
      )}
    </>
  );
}

/** Saves a node and everything under it as one JSON file. */
async function download(ns: string, path: string) {
  const data = await gcp<unknown>("database", nodePath(ns, path));
  saveFile(JSON.stringify(data ?? {}, null, 2), downloadName(ns, path));
}

/** Writes a JSON file's keys as children of a node, in one update: each
 *  replaces the child of the same key, and the others stay. */
function Import({ ns, path, onClose, onDone }: { ns: string; path: string; onClose: () => void; onDone: () => void }) {
  const where = "/" + path;
  return (
    <ImportJsonDialog
      title={`Import JSON into ${where}`}
      description={`Choose a JSON file with an object: each of its keys becomes a child of ${where}.`}
      note="A key that's already here is replaced, with everything under it. Other keys stay."
      parse={(json) => {
        const data = importChildren(json);
        const names = Object.keys(data).sort();
        return { data, count: keys(names.length), summary: names.length > 1 ? `${names[0]} to ${names[names.length - 1]}` : names[0] ?? "" };
      }}
      run={async (data) => {
        await gcp("database", nodePath(ns, path), "PATCH", data);
        notify(`Imported ${keys(Object.keys(data).length)} into ${where}.`);
        onDone();
      }}
      onClose={onClose}
    />
  );
}

// design-studio: local-stack / Console {"screen":"rtdb-rules"}
/** The security rules the emulator holds for a database: what clients and
 *  SDKs are checked against. The console reaches it as owner, so they don't
 *  apply to its own reads and writes. */
function Rules({ ns, onClose }: { ns: string; onClose: () => void }) {
  const rules = useFetch(() => gcp<unknown>("database", nodePath(ns, ".settings/rules")), [ns]);
  return (
    <AppDialog title={`Rules for ${ns}`} description="Clients and SDKs follow these rules. The console's reads and writes skip them." onClose={onClose} actions={<Button onClick={onClose}>Close</Button>}>
      {rules.error ? (
        <p role="alert" className="m-0 text-sm text-destructive">{rules.error}</p>
      ) : rules.data === undefined ? (
        <p className="m-0 text-faint">Loading…</p>
      ) : (
        <JsonViewer value={rules.data} label="Rules as JSON" className="max-h-[420px] rounded-lg border bg-background" />
      )}
    </AppDialog>
  );
}
