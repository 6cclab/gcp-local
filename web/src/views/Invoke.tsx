// design-studio: local-stack / Console {"screen":"invoke"}
// Calls a function or a Cloud Run service: an event as Eventarc delivers
// it, or an HTTP request; then the result, the call's log entries and the
// recent calls.

import { PlayIcon } from "lucide-react";
import { useEffect, useState } from "react";
import { gcp, proxyURL } from "../api";
import { JsonField } from "@/components/code-editor";
import { LogLine } from "@/components/log-line";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Empty } from "@/components/ui/empty";
import { Field, FieldGroup, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Table, TableBody, TableCell, TableRow } from "@/components/ui/table";
import { useRun } from "@/lib/run";
import { useApp } from "../App";
import { duration, eventCall, httpPath, triggerKind, type Call } from "../lib/invoke";
import { clock, message, resourceFilter, source, withSince, type LogEntry } from "../lib/logs";
import type { Obj } from "../lib/edit";

interface Result {
  at: string;
  ok: boolean;
  status: number;
  ms: number;
  label: string; // "messageId 15", "GET /path"
  body?: string;
}

const statusHeader = "X-Local-Stack-Function-Status";

function loadCalls(key: string): Result[] {
  try {
    return JSON.parse(localStorage.getItem(key) ?? "[]");
  } catch {
    return [];
  }
}

function saveCalls(key: string, calls: Result[]) {
  try {
    localStorage.setItem(key, JSON.stringify(calls.slice(0, 10)));
  } catch {
    // storage unavailable: the list lasts for this page only
  }
}

export function Invoke({ service, item }: { service: string; item: Obj }) {
  const { project } = useApp();
  const name = String(item.name);
  const id = name.split("/").pop()!;
  const isFunction = service === "functions";
  const kind = isFunction ? triggerKind(item as { eventTrigger?: never }) : "http";
  const url = String((isFunction ? item.url ?? (item.serviceConfig as Obj | undefined)?.uri : item.uri) ?? "");
  const key = `gcp-local.calls.${name}`;
  const [data, setData] = useState(kind === "storage" ? "uploads/example.txt" : '{\n  "hello": "world"\n}');
  const [attrs, setAttrs] = useState("");
  const [method, setMethod] = useState("POST");
  const [path, setPath] = useState("/");
  const { run, busy } = useRun();
  const [result, setResult] = useState<Result | null>(null);
  const [calls, setCalls] = useState<Result[]>(() => loadCalls(key));
  const [logs, setLogs] = useState<LogEntry[] | null>(null);
  const filter = resourceFilter(service, isFunction ? "functions" : "services", id);

  const fetchLogs = async (since: string) => {
    try {
      const res = await gcp<{ entries?: LogEntry[] }>("logging", "/v2/entries:list", "POST", { resourceNames: [`projects/${project}`], filter: withSince(filter, new Date(since)), orderBy: "timestamp desc", pageSize: 20 });
      setLogs(res.entries ?? []);
    } catch {
      setLogs([]);
    }
  };
  useEffect(() => {
    if (result) fetchLogs(result.at);
  }, [result]); // eslint-disable-line react-hooks/exhaustive-deps

  const invoke = () =>
    run(async () => {
      const started = new Date();
      const msgId = String(Date.now());
      let call: Call;
      if (kind === "pubsub" || kind === "storage") call = eventCall(name, item, data, attrs, msgId, started);
      else call = { path: httpPath(url, path), method, headers: { "Content-Type": "application/json" }, body: method === "GET" || method === "DELETE" ? "" : data };
      const t0 = performance.now();
      let r: Result;
      try {
        const res = await fetch(proxyURL(service, call.path), { method: call.method, headers: call.headers, body: call.body || undefined });
        const body = await res.text();
        const status = Number(res.headers.get(statusHeader) ?? res.status);
        r = { at: started.toISOString(), ok: status < 300, status, ms: performance.now() - t0, label: kind === "http" ? `${call.method} ${httpPath("", path)}` : `messageId ${msgId}`, body: kind === "http" || status >= 300 ? body : undefined };
      } catch (e) {
        r = { at: started.toISOString(), ok: false, status: 0, ms: performance.now() - t0, label: (e as Error).message };
      }
      setResult(r);
      const next = [r, ...calls].slice(0, 10);
      setCalls(next);
      saveCalls(key, next);
    });

  if (kind === "firestore") {
    return (
      <Card>
        <Empty>
          Firestore triggers call {id} when a matching document changes. Write a document to call it: the emulator sends the event.
        </Empty>
      </Card>
    );
  }
  return (
    <div className="grid min-h-0 flex-1 grid-cols-[minmax(0,1fr)_minmax(0,1fr)] gap-3">
      <Card>
        <CardHeader>
          <CardTitle>{kind === "pubsub" ? "Send a message" : kind === "storage" ? "Send an object change" : "Send a request"}</CardTitle>
          <CardDescription className="ml-auto">{kind === "http" ? url : String((item.eventTrigger as Obj).eventType).split(".").slice(-2).join(".")}</CardDescription>
        </CardHeader>
        <CardContent className="p-4">
          <FieldGroup>
            {kind === "http" && (
              <div className="flex gap-2">
                <Field className="w-[110px]">
                  <FieldLabel htmlFor="invoke-method">method</FieldLabel>
                  <Select value={method} onValueChange={(v) => v && setMethod(v)}>
                    <SelectTrigger id="invoke-method" className="font-mono">
                      <SelectValue />
                    </SelectTrigger>
                    <SelectContent>
                      {["GET", "POST", "PUT", "PATCH", "DELETE"].map((m) => <SelectItem key={m} value={m}>{m}</SelectItem>)}
                    </SelectContent>
                  </Select>
                </Field>
                <Field className="flex-1">
                  <FieldLabel htmlFor="invoke-path">path</FieldLabel>
                  <Input id="invoke-path" className="font-mono" value={path} onChange={(e) => setPath(e.target.value)} />
                </Field>
              </div>
            )}
            {kind === "storage" ? (
              <Field>
                <FieldLabel htmlFor="invoke-object">object</FieldLabel>
                <Input id="invoke-object" className="font-mono" value={data} onChange={(e) => setData(e.target.value)} />
              </Field>
            ) : (
              (kind !== "http" || (method !== "GET" && method !== "DELETE")) && (
                <Field>
                  <FieldLabel>{kind === "http" ? "body" : "data"}</FieldLabel>
                  <JsonField label={kind === "http" ? "body" : "data"} value={data} onChange={setData} />
                </Field>
              )
            )}
            {kind === "pubsub" && (
              <Field>
                <FieldLabel htmlFor="invoke-attributes">attributes</FieldLabel>
                <Input id="invoke-attributes" className="font-mono" value={attrs} onChange={(e) => setAttrs(e.target.value)} placeholder="region=eu" />
              </Field>
            )}
            <p className="my-[1em] text-sm text-pretty text-muted-foreground">
              {kind === "pubsub" && <>Sent straight to the function as a Pub/Sub CloudEvent, as Eventarc delivers it. Nothing is published to <span className="font-mono">{String((item.eventTrigger as Obj).pubsubTopic).split("/").pop()}</span>.</>}
              {kind === "storage" && <>Sent straight to the function as the Cloud Storage CloudEvent Eventarc delivers. The bucket isn't changed.</>}
              {kind === "http" && <>Sent to {url || "its URL"} through the console.</>}
            </p>
            <Button variant="default" size="block" disabled={busy} onClick={invoke}>
              {busy ? "Invoking…" : "Invoke"}
              <PlayIcon data-icon="inline-end" />
            </Button>
          </FieldGroup>
        </CardContent>
      </Card>
      <Card>
        <CardHeader>
          <CardTitle>Result</CardTitle>
          {result && <CardDescription className="ml-auto">{clock(result.at)}</CardDescription>}
        </CardHeader>
        <CardContent>
          {!result && <Empty>Invoke to see the result here.</Empty>}
          {result && (
            <>
              <div className="flex items-center gap-2.5 border-b px-4 py-3.5" data-testid="invoke-result">
                <Badge variant={result.ok ? "ok" : "destructive"} dot>
                  {result.ok ? "succeeded" : result.status ? `failed (${result.status})` : "failed"}
                </Badge>
                <span className="font-mono text-[15px] leading-[normal] font-medium tracking-[-0.01em] tabular-nums">{duration(result.ms)}</span>
                <span className="ml-auto font-mono text-xs text-faint">{result.label}</span>
              </div>
              {result.body && <div className="max-h-40 overflow-auto border-b px-4 py-3 font-mono text-sm/5 whitespace-pre-wrap text-muted-foreground [overflow-wrap:anywhere]">{result.body}</div>}
              <div className="flex px-4 pt-3 pb-1 font-mono text-xs text-faint">
                logs from this call
                <button className="ml-auto" onClick={() => fetchLogs(result.at)}>Refresh</button>
              </div>
              {logs?.map((e, i) => (
                <LogLine key={e.insertId ?? i} time={clock(e.timestamp)} source={source(e)}>
                  {message(e)}
                </LogLine>
              ))}
              {logs?.length === 0 && <Empty>No entries yet. The function may still be starting: refresh in a moment.</Empty>}
            </>
          )}
          {calls.length > 0 && (
            <>
              <div className="px-4 pt-4 pb-1 font-mono text-xs text-faint">recent calls</div>
              <Table aria-label="Recent calls">
                <colgroup>
                  <col className="w-[94px]" />
                  <col />
                  <col className="w-[108px]" />
                  <col className="w-[86px]" />
                </colgroup>
                <TableBody>
                  {calls.map((c, i) => (
                    <TableRow key={c.at + i}>
                      <TableCell className="font-mono text-faint">{clock(c.at)}</TableCell>
                      <TableCell className="font-mono">{c.label}</TableCell>
                      <TableCell>
                        <Badge variant={c.ok ? "ok" : "destructive"}>{c.ok ? "succeeded" : "failed"}</Badge>
                      </TableCell>
                      <TableCell className="text-right font-mono text-muted-foreground tabular-nums">{duration(c.ms)}</TableCell>
                    </TableRow>
                  ))}
                </TableBody>
              </Table>
            </>
          )}
        </CardContent>
      </Card>
    </div>
  );
}
