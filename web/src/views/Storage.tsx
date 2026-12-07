// design-studio: local-stack / Console {"screen":"resources"}
// design-studio: local-stack / Console {"screen":"objects-preview"}
// design-studio: local-stack / Console {"screen":"objects-preview-text"}
// design-studio: local-stack / Console {"screen":"objects-preview-none"}
// design-studio: local-stack / Console {"screen":"objects-preview-large"}
// A bucket's objects: browse by folder, upload, download, delete.

import { DownloadIcon, FileIcon, FolderIcon, RefreshCwIcon, Trash2Icon, UploadIcon, XIcon } from "lucide-react";
import { useRef, useState } from "react";
import { gcp, proxyURL, useFetch } from "../api";
import { ConfirmDialog } from "@/components/dialogs";
import { EmptyState, StackArt } from "@/components/empty-state";
import { ObjectPreview } from "@/components/object-preview";
import { PageHeader } from "@/components/page";
import { PathBreadcrumb } from "@/components/path-breadcrumb";
import { RowCheckbox } from "@/components/row-checkbox";
import { Button } from "@/components/ui/button";
import { Card, CardAction, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { previewKind, TEXT_PREVIEW_MAX_BYTES } from "@/lib/preview";
import { useSelection } from "@/lib/selection";
import { useApp } from "../App";
import { sizeText } from "../lib/overview";
import { clock, when } from "../lib/logs";
import { Link, navigate, notify } from "../ui";
import { Work } from "./Resources";

interface Obj {
  name: string;
  size: string;
  contentType?: string;
  updated?: string;
  generation?: string;
  storageClass?: string;
}

export function Objects({ bucket, prefix }: { bucket: string; prefix: string }) {
  const { project, scope } = useApp();
  const file = useRef<HTMLInputElement>(null);
  const { sel, toggle, clear } = useSelection<string>();
  const [confirm, setConfirm] = useState(false);
  const [open, setOpen] = useState<{ location: string; name: string }>();
  const location = JSON.stringify([scope, bucket, prefix]);
  const b = encodeURIComponent(bucket);
  const list = useFetch(
    () => gcp<{ items?: Obj[]; prefixes?: string[] }>("storage", `/storage/v1/b/${b}/o?delimiter=%2F&prefix=${encodeURIComponent(prefix)}`),
    [bucket, prefix],
  );
  const go = (p: string) => {
    setOpen(undefined);
    navigate({ page: "list", scope, service: "storage", type: "objects", params: { bucket, prefix: p } });
  };
  const items = list.data?.items ?? [];
  const preview = open?.location === location ? items.find((o) => o.name === open.name) : undefined;
  const openPicker = () => file.current?.click();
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
    clear();
    list.reload();
  };
  return (
    <Work service="storage">
      <PageHeader
        crumb={
          <>
            {project} / Cloud Storage / <Link to={{ page: "list", scope, service: "storage", type: "buckets", params: {} }}>buckets</Link> /{" "}
            <Link to={{ page: "resource", scope, service: "storage", type: "buckets", id: bucket, params: {}, tab: "" }}>{bucket}</Link>
          </>
        }
        title="Objects"
        below={<PathBreadcrumb root={bucket} segments={parts} onPick={(n) => go(n === 0 ? "" : parts.slice(0, n).join("/") + "/")} />}
      />
      <div className={preview ? "grid min-h-0 flex-1 grid-cols-[minmax(0,1fr)_420px] gap-3" : "flex min-h-0 flex-1"}>
        <Card className="min-w-0 flex-1">
          <CardHeader>
            <CardTitle>{prefix || "All objects"}</CardTitle>
            {sel.size > 0 && <span className="font-mono text-xs text-faint">{sel.size} selected</span>}
            <CardAction>
              <Button variant="destructive" disabled={sel.size === 0} onClick={() => setConfirm(true)}>
                Delete
                <Trash2Icon data-icon="inline-end" />
              </Button>
              <Button onClick={list.reload} title="Refresh"><RefreshCwIcon /></Button>
              <input ref={file} type="file" multiple className="hidden" onChange={(e) => upload(e.target.files)} aria-label="Files to upload" />
              <Button variant="default" onClick={openPicker}>
                Upload
                <UploadIcon data-icon="inline-end" />
              </Button>
            </CardAction>
          </CardHeader>
          <CardContent>
            <Table aria-label={`Objects in ${bucket}`}>
              <colgroup>
                <col className="w-[36px]" />
                <col />
                <col className="w-[152px]" />
                <col className="w-[102px]" />
                <col className="w-[92px]" />
                <col className="w-[56px]" />
              </colgroup>
              <TableHeader>
                <TableRow className="h-[34px]">
                  <TableHead />
                  <TableHead>name</TableHead>
                  <TableHead>type</TableHead>
                  <TableHead className="text-right">size</TableHead>
                  <TableHead className="text-right">updated</TableHead>
                  <TableHead />
                </TableRow>
              </TableHeader>
              <TableBody>
                {folders.map((f) => (
                  <TableRow key={f} className="cursor-pointer hover:bg-accent" onClick={() => go(f)}>
                    <TableCell />
                    <TableCell className="font-mono">
                      <span className="flex items-center gap-2">
                        <FolderIcon className="size-3.5 flex-none" />
                        <span className="truncate">{f.slice(prefix.length)}</span>
                      </span>
                    </TableCell>
                    <TableCell />
                    <TableCell />
                    <TableCell />
                    <TableCell />
                  </TableRow>
                ))}
                {items.map((o) => {
                  const on = sel.has(o.name);
                  const active = preview?.name === o.name;
                  const togglePreview = () => setOpen(active ? undefined : { location, name: o.name });
                  return (
                    <TableRow key={o.name} className="cursor-pointer hover:bg-accent" data-state={on || active ? "selected" : undefined} onClick={togglePreview}>
                      <TableCell className="overflow-visible">
                        <RowCheckbox checked={on} onToggle={() => toggle(o.name)} label={`Select ${o.name.slice(prefix.length)}`} />
                      </TableCell>
                      <TableCell className="font-mono">
                        <button type="button" className="block max-w-full cursor-pointer truncate text-left" aria-expanded={active} onClick={(e) => {
                          e.stopPropagation();
                          togglePreview();
                        }}>{o.name.slice(prefix.length)}</button>
                      </TableCell>
                      <TableCell className="font-mono text-faint">{o.contentType}</TableCell>
                      <TableCell className="text-right font-mono text-muted-foreground tabular-nums">{sizeText(Number(o.size))}</TableCell>
                      <TableCell className="text-right font-mono text-faint tabular-nums">{clock(o.updated)}</TableCell>
                      <TableCell className="text-right">
                        <a className="inline-flex" href={objectURL(b, o.name)} onClick={(e) => e.stopPropagation()} download={o.name.split("/").pop()} title={`Download ${o.name}`}>
                          <DownloadIcon className="size-3.5" />
                        </a>
                      </TableCell>
                    </TableRow>
                  );
                })}
              </TableBody>
            </Table>
            {list.error ? (
              <EmptyState art={<StackArt icon={FileIcon} error />} title="Couldn't load objects" mono
                actions={<Button variant="secondary" onClick={list.reload}>Try again</Button>}>
                {list.error}
              </EmptyState>
            ) : list.data && items.length + folders.length === 0 && (
              <EmptyState art={<StackArt icon={FileIcon} />} title={`No objects in ${bucket}${prefix ? `/${prefix}` : ""}`}
                actions={<Button variant="default" onClick={openPicker}>Upload files</Button>}>
                Upload files to add some.
              </EmptyState>
            )}
          </CardContent>
        </Card>
        {preview && <ObjectPane key={JSON.stringify([location, preview.name, preview.generation])} bucket={b} object={preview} onClose={() => setOpen(undefined)} />}
      </div>
      {confirm && (
        <ConfirmDialog title={sel.size === 1 ? `Delete ${[...sel][0]}?` : `Delete ${sel.size} objects?`} onConfirm={del} onClose={() => setConfirm(false)}>
          This deletes {[...sel].join(", ")} from {bucket}. It can't be undone, unless the bucket keeps versions.
        </ConfirmDialog>
      )}
    </Work>
  );
}

function objectURL(encodedBucket: string, name: string, generation?: string) {
  const query = new URLSearchParams({ alt: "media" });
  if (generation) query.set("generation", generation);
  return proxyURL("storage", `/storage/v1/b/${encodedBucket}/o/${encodeURIComponent(name)}?${query}`);
}

function ObjectPane({ bucket, object, onClose }: { bucket: string; object: Obj; onClose: () => void }) {
  const { name, contentType, updated, generation, storageClass } = object;
  const size = Number(object.size);
  const url = objectURL(bucket, name, generation);
  const download = useRef<HTMLAnchorElement>(null);
  return (
    <Card className="min-w-0">
      <CardHeader>
        <div className="min-w-0">
          <CardTitle className="truncate font-mono text-base font-medium" title={name}>{name}</CardTitle>
          <div className="truncate font-mono text-xs text-faint">{contentType || "application/octet-stream"} · {sizeText(size)}</div>
        </div>
        <CardAction>
          <Button variant="ghost" size="icon-sm" onClick={() => download.current?.click()} aria-label={`Download ${name}`}><DownloadIcon /></Button>
          <a ref={download} hidden href={url} download={name.split("/").pop() || name} />
          <Button variant="ghost" size="icon-sm" onClick={onClose} aria-label="Close preview"><XIcon /></Button>
        </CardAction>
      </CardHeader>
      <ObjectPreview name={name} contentType={contentType} size={size}
        kind={previewKind(contentType, name, size, { text: TEXT_PREVIEW_MAX_BYTES })} load={url}
        meta={[["updated", updated && when(updated)], ["generation", generation], ["storage class", storageClass]]}
        onDownload={() => download.current?.click()} />
    </Card>
  );
}
