// design-studio: local-stack / Console {"screen":"resources"}
// A bucket's objects: browse by folder, upload, download, delete.

import { CheckIcon, DownloadIcon, FolderIcon, RefreshCwIcon, Trash2Icon, UploadIcon } from "lucide-react";
import { useRef, useState } from "react";
import { gcp, proxyURL, useFetch } from "../api";
import { useApp } from "../App";
import { sizeText } from "../lib/overview";
import { clock } from "../lib/logs";
import { Dialog, Link, navigate, notify } from "../ui";
import { Work } from "./Resources";

interface Obj {
  name: string;
  size: string;
  contentType?: string;
  updated?: string;
}

export function Objects({ bucket, prefix }: { bucket: string; prefix: string }) {
  const { project, scope } = useApp();
  const file = useRef<HTMLInputElement>(null);
  const [sel, setSel] = useState<Set<string>>(new Set());
  const [confirm, setConfirm] = useState(false);
  const b = encodeURIComponent(bucket);
  const list = useFetch(
    () => gcp<{ items?: Obj[]; prefixes?: string[] }>("storage", `/storage/v1/b/${b}/o?delimiter=%2F&prefix=${encodeURIComponent(prefix)}`),
    [bucket, prefix],
  );
  const go = (p: string) => navigate({ page: "list", scope, service: "storage", type: "objects", params: { bucket, prefix: p } });
  const items = list.data?.items ?? [];
  const folders = list.data?.prefixes ?? [];
  const parts = prefix.split("/").filter(Boolean);
  const upload = async (files: FileList | null) => {
    if (!files) return;
    for (const f of Array.from(files)) {
      try {
        await gcp("storage", `/upload/storage/v1/b/${b}/o?uploadType=media&name=${encodeURIComponent(prefix + f.name)}`, "POST", f, { "Content-Type": f.type || "application/octet-stream" });
        notify(`Uploaded ${f.name}.`);
      } catch (e) {
        notify(`${f.name}: ${(e as Error).message}`, true);
      }
    }
    if (file.current) file.current.value = "";
    list.reload();
  };
  const del = async () => {
    setConfirm(false);
    const errs: string[] = [];
    for (const n of sel) {
      try {
        await gcp("storage", `/storage/v1/b/${b}/o/${encodeURIComponent(n)}`, "DELETE");
      } catch (e) {
        errs.push(`${n}: ${(e as Error).message}`);
      }
    }
    if (errs.length) notify(errs.join("\n"), true);
    else notify(sel.size === 1 ? `Deleted ${[...sel][0]}.` : `Deleted ${sel.size} objects.`);
    setSel(new Set());
    list.reload();
  };
  const grid = "14px minmax(0,1fr) 140px 90px 80px 34px";
  return (
    <Work service="storage">
      <div className="head">
        <div style={{ minWidth: 0 }}>
          <div className="crumb">
            {project} / Cloud Storage / <Link to={{ page: "list", scope, service: "storage", type: "buckets", params: {} }}>buckets</Link> /{" "}
            <Link to={{ page: "resource", scope, service: "storage", type: "buckets", id: bucket, params: {}, tab: "" }}>{bucket}</Link>
          </div>
          <h1>Objects</h1>
          <div className="objpath" style={{ marginTop: 6 }}>
            <a onClick={() => go("")}>{bucket}</a>
            {parts.map((p, i) => (
              <span key={i} style={{ display: "contents" }}>
                <span className="faint">/</span>
                <a onClick={() => go(parts.slice(0, i + 1).join("/") + "/")}>{p}</a>
              </span>
            ))}
          </div>
        </div>
      </div>
      <section className="panel bk" style={{ flex: 1 }}>
        <div className="ph">
          <h2>{prefix || "All objects"}</h2>
          {sel.size > 0 && <span className="faint mono" style={{ fontSize: 11 }}>{sel.size} selected</span>}
          <span className="spacer"></span>
          <button className="btn danger" disabled={sel.size === 0} onClick={() => setConfirm(true)}>
            Delete
            <Trash2Icon />
          </button>
          <button className="btn" onClick={list.reload} title="Refresh"><RefreshCwIcon /></button>
          <input ref={file} type="file" multiple className="hidden-file" onChange={(e) => upload(e.target.files)} aria-label="Files to upload" />
          <button className="btn primary" onClick={() => file.current?.click()}>
            Upload
            <UploadIcon />
          </button>
        </div>
        <div className="table scroll">
          <div className="tr th" style={{ gridTemplateColumns: grid }}>
            <span></span>
            <span>name</span>
            <span>type</span>
            <span className="r">size</span>
            <span className="r">updated</span>
            <span></span>
          </div>
          {folders.map((f) => (
            <div key={f} className="tr click" style={{ gridTemplateColumns: grid }} onClick={() => go(f)}>
              <span></span>
              <span className="mono ell" style={{ display: "flex", gap: 8, alignItems: "center" }}>
                <FolderIcon size={14} />
                {f.slice(prefix.length)}
              </span>
              <span></span>
              <span></span>
              <span></span>
              <span></span>
            </div>
          ))}
          {items.map((o) => {
            const on = sel.has(o.name);
            return (
              <div key={o.name} className={"tr" + (on ? " sel" : "")} style={{ gridTemplateColumns: grid }}>
                <span
                  className={"box" + (on ? " on" : "")}
                  role="checkbox"
                  aria-checked={on}
                  onClick={() => setSel((s) => {
                    const n = new Set(s);
                    if (on) n.delete(o.name);
                    else n.add(o.name);
                    return n;
                  })}
                >
                  {on && <CheckIcon size={11} />}
                </span>
                <span className="mono ell">{o.name.slice(prefix.length)}</span>
                <span className="mono faint ell">{o.contentType}</span>
                <span className="mono num r muted">{sizeText(Number(o.size))}</span>
                <span className="mono num r faint">{clock(o.updated)}</span>
                <a className="r" href={proxyURL("storage", `/storage/v1/b/${b}/o/${encodeURIComponent(o.name)}?alt=media`)} download={o.name.split("/").pop()} title={`Download ${o.name}`}>
                  <DownloadIcon size={14} />
                </a>
              </div>
            );
          })}
          {list.data && items.length + folders.length === 0 && <div className="empty">No objects{prefix ? ` under ${prefix}` : ""}. Upload files to add some.</div>}
          {list.error && <div className="empty err">{list.error}</div>}
        </div>
      </section>
      {confirm && (
        <Dialog title={sel.size === 1 ? `Delete ${[...sel][0]}?` : `Delete ${sel.size} objects?`} onClose={() => setConfirm(false)}>
          <p>This deletes {[...sel].join(", ")} from {bucket}. It can't be undone, unless the bucket keeps versions.</p>
          <div className="acts">
            <button className="btn" onClick={() => setConfirm(false)}>Cancel</button>
            <button className="btn danger" onClick={del}>Delete</button>
          </div>
        </Dialog>
      )}
    </Work>
  );
}
