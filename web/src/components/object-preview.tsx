import { FileIcon } from "lucide-react";
import { Fragment, useEffect, useState } from "react";
import { CodeEditor } from "@/components/code-editor";
import { EmptyState, FileArt, StackArt } from "@/components/empty-state";
import { Button } from "@/components/ui/button";
import { CardContent, CardFooter } from "@/components/ui/card";
import { sizeText } from "@/lib/overview";
import { isJsonType, previewType, TEXT_PREVIEW_MAX_BYTES, type PreviewKind } from "@/lib/preview";
import { attempt } from "@/lib/run";

type Load = string | ((signal: AbortSignal) => Promise<ArrayBuffer>);

type Props = {
  name: string;
  contentType?: string;
  size: number;
  kind: PreviewKind;
  load: Load;
  meta: [label: string, value: string | undefined][];
  onDownload: () => void;
  downloading?: boolean;
  maxBytes?: number;
};

export function ObjectPreview({ name, contentType, size, kind, load, meta, onDownload, downloading, maxBytes = TEXT_PREVIEW_MAX_BYTES }: Props) {
  const type = previewType(contentType, name);
  const [retry, setRetry] = useState(0);
  const download = <Button variant="default" disabled={downloading} onClick={onDownload}>Download</Button>;
  return (
    <>
      <CardContent className="overflow-hidden">
        {kind === "none" ? (
          <EmptyState className="px-4 py-5" art={<FileArt kind="archive" />} title={`No preview for ${contentType?.trim() || type}`} actions={download} />
        ) : kind === "large" ? (
          <EmptyState className="px-4 py-5" art={<FileArt kind="text" />} title="Too large to preview" actions={download}>
            {name} is {sizeText(size)}. Previews stop at {maxBytes / 1_000_000} MB.
          </EmptyState>
        ) : (
          <PreviewContent key={retry} name={name} type={type} kind={kind} load={load} onRetry={() => setRetry((n) => n + 1)} />
        )}
      </CardContent>
      <CardFooter>
        <dl className="m-0 grid w-full grid-cols-[104px_minmax(0,1fr)] gap-x-3 gap-y-1 font-mono text-xs">
          {meta.map(([label, value]) => (
            <Fragment key={label}>
              <dt className="text-faint">{label}</dt>
              <dd className="m-0 truncate text-muted-foreground" title={value}>{value || "—"}</dd>
            </Fragment>
          ))}
        </dl>
      </CardFooter>
    </>
  );
}

type PreviewResult = { value: string } | { error: string };

function PreviewContent({ name, type, kind, load, onRetry }: {
  name: string;
  type: string;
  kind: Exclude<PreviewKind, "none" | "large">;
  load: Load;
  onRetry: () => void;
}) {
  const direct = typeof load === "string" && kind !== "pdf" && kind !== "text" ? load : undefined;
  const [result, setResult] = useState<PreviewResult>();
  const [mediaError, setMediaError] = useState(false);
  const [mediaReady, setMediaReady] = useState(false);

  useEffect(() => {
    if (direct !== undefined) return;
    const controller = new AbortController();
    const { signal } = controller;
    let objectURL: string | undefined;
    void attempt(async () => {
      let bytes: ArrayBuffer;
      if (typeof load === "string") {
        const response = await fetch(load, { signal });
        if (!response.ok) throw new Error(`Could not load the object (HTTP ${response.status}).`);
        bytes = await response.arrayBuffer();
      } else {
        bytes = await load(signal);
      }
      if (signal.aborted) return;
      if (kind === "text") {
        setResult({ value: new TextDecoder().decode(bytes) });
      } else {
        // The PDF viewer must receive a blob with a MIME type we control.
        objectURL = URL.createObjectURL(new Blob([bytes], { type: kind === "pdf" ? "application/pdf" : type }));
        setResult({ value: objectURL });
      }
    }, (error) => {
      if (!signal.aborted) setResult({ error });
    });
    return () => {
      controller.abort();
      if (objectURL) URL.revokeObjectURL(objectURL);
    };
  }, [direct, kind, load, type]);

  const error = result && "error" in result ? result.error : undefined;
  if (error !== undefined || mediaError) {
    return (
      <EmptyState className="px-4 py-5" art={<StackArt icon={FileIcon} error />} title="Could not load preview" mono
        actions={<Button variant="secondary" onClick={onRetry}>Try again</Button>}>
        {error ?? "The browser could not load this media."}
      </EmptyState>
    );
  }

  const value = direct ?? (result && "value" in result ? result.value : undefined);
  const loading = <p role="status" className="m-0 px-4 py-3 text-muted-foreground">Loading…</p>;
  if (value === undefined) return loading;

  switch (kind) {
    case "text":
      return <CodeEditor value={value} label={name} language={isJsonType(type) ? "json" : "text"} readOnly lineNumbers />;
    case "pdf":
      return <iframe title={name} src={value} className="min-h-0 w-full flex-1 border-0" />;
  }

  const mediaEvents = {
    onError: () => setMediaError(true),
    onLoadedMetadata: () => setMediaReady(true),
  };
  const fit = "min-h-0 w-full flex-1 bg-background object-contain";
  return (
    <div className="relative flex min-h-0 flex-1 flex-col">
      {!mediaReady && <div className="absolute inset-x-0 top-0 z-10">{loading}</div>}
      {kind === "image" ? (
        <img src={value} alt={name} onError={mediaEvents.onError} onLoad={() => setMediaReady(true)} className={fit} />
      ) : kind === "video" ? (
        <video src={value} aria-label={name} controls preload="metadata" {...mediaEvents} className={fit} />
      ) : (
        <div className="flex flex-1 items-center px-4">
          <audio src={value} aria-label={name} controls preload="metadata" {...mediaEvents} className="w-full" />
        </div>
      )}
    </div>
  );
}
