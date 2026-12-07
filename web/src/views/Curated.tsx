// design-studio: local-stack / Console {"screen":"resource"}
// The actions some types have beside their fields: a subscription's
// messages, publishing to a topic, a secret's versions, a job's runs, a
// BigQuery dataset's queries, a table's rows and an alert policy's incidents.

import { CheckIcon, DownloadIcon, PlayIcon, PlusIcon, RefreshCwIcon, SendIcon } from "lucide-react";
import { useState } from "react";
import { api, gcp, useFetch } from "../api";
import { JsonField, JsonViewer, SqlField } from "@/components/code-editor";
import { MessageCard } from "@/components/message-card";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardAction, CardContent, CardDescription, CardFooter, CardHeader, CardTitle } from "@/components/ui/card";
import { Empty } from "@/components/ui/empty";
import { Field, FieldGroup, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Textarea } from "@/components/ui/textarea";
import { attempt, useRun } from "@/lib/run";
import { useSelection } from "@/lib/selection";
import { cn } from "@/lib/utils";
import { useApp } from "../App";
import { type Field as BQField, type Row as BQRow, resultTable, rowCount } from "../lib/bigquery";
import type { Params } from "../lib/catalog";
import { clock, when } from "../lib/logs";
import { decodeText, encodeText, parsePairs } from "../lib/text";
import { Link, notify } from "../ui";

interface Received {
  ackId: string;
  deliveryAttempt?: number;
  message: { messageId: string; publishTime?: string; data?: string; attributes?: Record<string, string> };
}

/** Pull and ack a pull subscription's messages. */
export function Messages({ subscription }: { subscription: string }) {
  const [msgs, setMsgs] = useState<Received[] | null>(null);
  const { sel, toggle, clear } = useSelection<string>();
  const pull = async () => {
    const res = await attempt(() => gcp<{ receivedMessages?: Received[] }>("pubsub", `${subscription}:pull`, "POST", { maxMessages: 20, returnImmediately: true }));
    if (!res) return;
    setMsgs(res.receivedMessages ?? []);
    clear();
  };
  const ack = async () => {
    const acked = await attempt(async () => {
      await gcp("pubsub", `${subscription}:acknowledge`, "POST", { ackIds: [...sel] });
      return true;
    });
    if (!acked) return;
    setMsgs((m) => (m ?? []).filter((x) => !sel.has(x.ackId)));
    notify(sel.size === 1 ? "Acked 1 message." : `Acked ${sel.size} messages.`);
    clear();
  };
  return (
    <Card>
      <CardHeader>
        <CardTitle>Messages</CardTitle>
        {sel.size > 0 && <CardDescription>{sel.size} selected</CardDescription>}
        <CardAction>
          <Button disabled={sel.size === 0} onClick={ack}>
            Ack
            <CheckIcon data-icon="inline-end" />
          </Button>
          <Button onClick={pull}>
            Pull
            <DownloadIcon data-icon="inline-end" />
          </Button>
        </CardAction>
      </CardHeader>
      <CardContent>
        {msgs === null && <Empty>Pull to see waiting messages. Messages you don't ack come back after the ack deadline.</Empty>}
        {msgs?.length === 0 && <Empty>No messages waiting.</Empty>}
        {msgs?.map((m) => {
          const text = m.message.data ? decodeText(m.message.data) : "";
          return (
            <MessageCard
              key={m.ackId}
              pick={{ checked: sel.has(m.ackId), onToggle: () => toggle(m.ackId), label: `Select message ${m.message.messageId}` }}
              meta={
                <>
                  <span>{m.message.messageId}</span>
                  <span>{clock(m.message.publishTime)}</span>
                  <span className="flex-1" />
                  {Object.entries(m.message.attributes ?? {}).map(([k, v]) => (
                    <Badge key={k}>{k}={v}</Badge>
                  ))}
                  {m.deliveryAttempt ? <span>attempt {m.deliveryAttempt}</span> : null}
                </>
              }
            >
              {text ?? `(binary) ${m.message.data}`}
            </MessageCard>
          );
        })}
      </CardContent>
    </Card>
  );
}

/** Publish a message to a topic. */
export function Publish({ topic }: { topic: string }) {
  const [data, setData] = useState('{\n  "hello": "world"\n}');
  const [attrs, setAttrs] = useState("");
  const { run, busy } = useRun();
  const publish = async () => {
    const res = await run(() => gcp<{ messageIds: string[] }>("pubsub", `${topic}:publish`, "POST", { messages: [{ data: encodeText(data), attributes: parsePairs(attrs) }] }));
    if (res) notify(`Published message ${res.messageIds[0]}.`);
  };
  return (
    <Card>
      <CardHeader>
        <CardTitle>Publish a message</CardTitle>
      </CardHeader>
      <CardContent className="p-4">
        <FieldGroup>
          <Field>
            <FieldLabel>data</FieldLabel>
            <JsonField label="data" value={data} onChange={setData} />
          </Field>
          <Field>
            <FieldLabel htmlFor="publish-attributes">attributes</FieldLabel>
            <Input id="publish-attributes" className="font-mono" value={attrs} onChange={(e) => setAttrs(e.target.value)} placeholder="region=eu, kind=order" />
          </Field>
          <Button variant="default" size="block" disabled={busy} onClick={publish}>
            Publish
            <SendIcon data-icon="inline-end" />
          </Button>
        </FieldGroup>
      </CardContent>
    </Card>
  );
}

interface Version {
  name: string;
  state: string;
  createTime?: string;
}

/** A secret's versions: add one, and read one's value on request. */
export function Versions({ secret }: { secret: string }) {
  const list = useFetch(() => gcp<{ versions?: Version[] }>("secretmanager", `/v1/${secret}/versions`), [secret]);
  const [shown, setShown] = useState<Record<string, string>>({});
  const [value, setValue] = useState("");
  const versions = [...(list.data?.versions ?? [])].sort((a, b) => Number(b.name.split("/").pop()) - Number(a.name.split("/").pop()));
  const add = async () => {
    const v = await attempt(() => gcp<Version>("secretmanager", `/v1/${secret}:addVersion`, "POST", { payload: { data: encodeText(value) } }));
    if (!v) return;
    setValue("");
    notify(`Added version ${v.name.split("/").pop()}.`);
    list.reload();
  };
  const reveal = async (name: string) => {
    if (shown[name] !== undefined) {
      const { [name]: _, ...rest } = shown;
      setShown(rest);
      return;
    }
    const res = await attempt(() => gcp<{ payload: { data: string } }>("secretmanager", `/v1/${name}:access`));
    if (res) setShown({ ...shown, [name]: decodeText(res.payload.data) ?? `(binary) ${res.payload.data}` });
  };
  return (
    <Card>
      <CardHeader>
        <CardTitle>Versions</CardTitle>
        <CardDescription className="ml-auto">{versions.length}</CardDescription>
      </CardHeader>
      <CardContent>
        {list.loading && !list.error && <Empty>Loading…</Empty>}
        {list.error && <Empty tone="error">{list.error}</Empty>}
        {versions.map((v) => (
          <div key={v.name} className="grid grid-cols-[minmax(0,1fr)_auto] gap-3 border-b px-4 py-3">
            <div className="min-w-0">
              <div className="flex items-center gap-2.5 font-mono text-xs text-faint">
                <span>version {v.name.split("/").pop()}</span>
                <span>{clock(v.createTime)}</span>
                <Badge variant={v.state === "ENABLED" ? "ok" : "outline"}>{v.state.toLowerCase()}</Badge>
              </div>
              {shown[v.name] !== undefined && <pre className="m-0 mt-1.5 font-mono text-sm leading-normal whitespace-pre-wrap text-foreground">{shown[v.name]}</pre>}
            </div>
            {v.state === "ENABLED" && (
              <Button onClick={() => reveal(v.name)}>{shown[v.name] !== undefined ? "Hide" : "Show value"}</Button>
            )}
          </div>
        ))}
        {list.data && versions.length === 0 && <Empty>No versions yet.</Empty>}
      </CardContent>
      <CardFooter className="flex-col items-stretch">
        <Field>
          <FieldLabel htmlFor="new-version">new version</FieldLabel>
          <Textarea id="new-version" rows={1} className="min-h-16" value={value} onChange={(e) => setValue(e.target.value)} aria-label="New version's value" />
        </Field>
        <Button variant="default" size="block" disabled={!value} onClick={add}>
          Add version
          <PlusIcon data-icon="inline-end" />
        </Button>
      </CardFooter>
    </Card>
  );
}

interface Execution {
  name: string;
  createTime?: string;
  completionTime?: string;
  runningCount?: number;
  succeededCount?: number;
  failedCount?: number;
  taskCount?: number;
}

/** Run a Cloud Run job, and its executions. */
export function JobRuns({ job, params }: { job: string; params: Params }) {
  const { scope } = useApp();
  const list = useFetch(() => gcp<{ executions?: Execution[] }>("run", `/v2/${job}/executions`), [job]);
  const start = async () => {
    const started = await attempt(async () => {
      await gcp("run", `/v2/${job}:run`, "POST", {});
      return true;
    });
    if (!started) return;
    notify("Started an execution.");
    list.reload();
  };
  const id = job.split("/").pop()!;
  const executions = list.data?.executions ?? [];
  return (
    <Card>
      <CardHeader>
        <CardTitle>Executions</CardTitle>
        <CardAction>
          <Button onClick={list.reload} title="Refresh"><RefreshCwIcon /></Button>
          <Button variant="default" onClick={start}>
            Run
            <PlayIcon data-icon="inline-end" />
          </Button>
        </CardAction>
      </CardHeader>
      <CardContent>
        {list.loading && !list.error && <Empty>Loading…</Empty>}
        {list.error && <Empty tone="error">{list.error}</Empty>}
        {executions.length > 0 && (
          <Table aria-label="Executions">
            <colgroup>
              <col className="w-[94px]" />
              <col />
              <col className="w-[108px]" />
              <col className="w-[86px]" />
            </colgroup>
            <TableBody>
              {executions.map((x) => {
                const status: [string, "info" | "destructive" | "ok" | "outline"] = x.runningCount ? ["running", "info"] : x.failedCount ? ["failed", "destructive"] : x.completionTime ? ["succeeded", "ok"] : ["starting", "outline"];
                const eid = x.name.split("/").pop()!;
                return (
                  // The ID is a real link (keyboard, open in a new tab), stretched over the row.
                  <TableRow key={x.name} className="relative hover:bg-accent">
                    <TableCell className="font-mono text-faint">{clock(x.createTime)}</TableCell>
                    <TableCell className="font-mono">
                      <Link to={{ page: "resource", scope, service: "run", type: "projects.locations.jobs.executions", id: eid, params: { ...params, jobsId: id }, tab: "" }} className="after:absolute after:inset-0">
                        {eid}
                      </Link>
                    </TableCell>
                    <TableCell>
                      <Badge variant={status[1]}>{status[0]}</Badge>
                    </TableCell>
                    <TableCell className="text-right font-mono text-muted-foreground tabular-nums">{x.succeededCount ?? 0}/{x.taskCount ?? 0}</TableCell>
                  </TableRow>
                );
              })}
            </TableBody>
          </Table>
        )}
        {list.data && !list.data.executions?.length && <Empty>No executions yet.</Empty>}
      </CardContent>
    </Card>
  );
}

/** What a job's task printed. */
export function TaskLog({ task }: { task: string }) {
  const log = useFetch(() => api<string>(`task-log?task=${encodeURIComponent(task)}`), [task]);
  return (
    <Card>
      <CardHeader>
        <CardTitle>Task log</CardTitle>
      </CardHeader>
      <CardContent className="px-4 py-3 font-mono text-sm/5 whitespace-pre-wrap text-muted-foreground [overflow-wrap:anywhere]">{log.data ?? log.error ?? "Loading…"}</CardContent>
    </Card>
  );
}

/** A result's rows as a table. Each column is at least 96px wide. */
function Rows({ header, rows }: { header: string[]; rows: string[][] }) {
  const last = header.length - 1;
  return (
    <CardContent className="max-h-[420px] border-t">
      <Table>
        <colgroup>
          {header.map((h, i) => <col key={h} className={i === 0 || i === last ? "w-[118px]" : "w-[108px]"} />)}
        </colgroup>
        <TableHeader>
          <TableRow className="h-8">
            {header.map((h) => <TableHead key={h} className="sticky top-0 h-8 truncate bg-card text-muted-foreground">{h}</TableHead>)}
          </TableRow>
        </TableHeader>
        <TableBody>
          {rows.map((r, i) => (
            <TableRow key={i} className="h-8">
              {r.map((c, j) => <TableCell key={j} className={cn("font-mono text-sm", c === "NULL" && "text-faint")} title={c}>{c}</TableCell>)}
            </TableRow>
          ))}
        </TableBody>
      </Table>
    </CardContent>
  );
}

/** Run a query with a dataset as its default, and see the rows. */
export function Query({ project, dataset }: { project: string; dataset: string }) {
  const [sql, setSql] = useState("SELECT 1 AS answer");
  const { run, busy } = useRun();
  const [error, setError] = useState("");
  const [result, setResult] = useState<{ header: string[]; rows: string[][]; total: string } | null>(null);
  const query = () =>
    run(async () => {
      setError("");
      try {
        const res = await gcp<{ schema?: { fields: BQField[] }; rows?: BQRow[]; totalRows?: string; jobComplete?: boolean }>("bigquery", `/bigquery/v2/projects/${project}/queries`, "POST", {
          query: sql, useLegacySql: false, defaultDataset: { projectId: project, datasetId: dataset }, maxResults: 100,
        });
        setResult({ ...resultTable(res.schema?.fields, res.rows), total: res.totalRows ?? "0" });
      } catch (e) {
        setResult(null);
        setError((e as Error).message);
      }
    });
  return (
    <Card>
      <CardHeader>
        <CardTitle>Query</CardTitle>
        {result && <CardDescription className="ml-auto">{rowCount(result.rows.length, result.total)}</CardDescription>}
      </CardHeader>
      <FieldGroup className="p-4">
        <Field>
          <FieldLabel>GoogleSQL, with {dataset} as the default dataset</FieldLabel>
          <SqlField label={`GoogleSQL, with ${dataset} as the default dataset`} value={sql} onChange={setSql} onSave={query} />
        </Field>
        <Button variant="default" size="block" disabled={busy} onClick={query}>
          {busy ? "Running…" : "Run query"}
          <PlayIcon data-icon="inline-end" />
        </Button>
        {error && <Empty tone="error" className="p-0">{error}</Empty>}
      </FieldGroup>
      {result && <Rows header={result.header} rows={result.rows} />}
    </Card>
  );
}

/** A table's first rows. */
export function TableRows({ project, dataset, table, fields }: { project: string; dataset: string; table: string; fields: BQField[] }) {
  const res = useFetch(() => gcp<{ rows?: BQRow[]; totalRows?: string }>("bigquery", `/bigquery/v2/projects/${project}/datasets/${dataset}/tables/${table}/data?maxResults=50`), [project, dataset, table]);
  const shown = res.data ? resultTable(fields, res.data.rows) : null;
  return (
    <Card>
      <CardHeader>
        <CardTitle>Rows</CardTitle>
        {shown && <CardDescription className="ml-auto">{rowCount(shown.rows.length, res.data?.totalRows)}</CardDescription>}
      </CardHeader>
      {res.loading && !res.error && <Empty>Loading…</Empty>}
      {res.error && <Empty tone="error">{res.error}</Empty>}
      {shown && shown.rows.length === 0 && <Empty>No rows yet. Stream rows in, or load them from Cloud Storage.</Empty>}
      {shown && shown.rows.length > 0 && <Rows header={shown.header} rows={shown.rows} />}
    </Card>
  );
}

interface Incident {
  ID: string;
  Condition: string;
  State: "open" | "closed";
  Summary: string;
  Opened: string;
  Closed: string;
}

interface Notification {
  id: number;
  time: string;
  type: string;
  recipient: string;
  payload: unknown;
}

/** An alert policy's incidents, open ones first. Cloud Monitoring has no
 *  API for them, so they come from the console's own. */
export function Incidents({ policy }: { policy: string }) {
  const list = useFetch(() => api<Incident[]>(`incidents?policy=${encodeURIComponent(policy)}`), [policy]);
  const outbox = useFetch(() => api<Notification[]>(`monitoring-outbox?policy=${encodeURIComponent(policy)}`), [policy]);
  return (
    <Card>
      <CardHeader>
        <CardTitle>Incidents</CardTitle>
        <CardAction>
          <Button onClick={() => { list.reload(); outbox.reload(); }} title="Refresh"><RefreshCwIcon /></Button>
        </CardAction>
      </CardHeader>
      <CardContent>
        {list.loading && !list.error && <Empty>Loading…</Empty>}
        {list.error && <Empty tone="error">{list.error}</Empty>}
        {(list.data ?? []).length > 0 && (
          <Table aria-label="Incidents">
            <colgroup>
              <col className="w-[78px]" />
              <col />
            </colgroup>
            <TableBody>
              {(list.data ?? []).map((x) => (
                <TableRow key={x.ID} title={x.Summary}>
                  <TableCell>
                    <Badge variant={x.State === "open" ? "destructive" : "ok"}>{x.State}</Badge>
                  </TableCell>
                  <TableCell>
                    {x.Condition} <span className="font-mono text-faint">{x.State === "open" ? `since ${when(x.Opened)}` : `${when(x.Opened)} to ${when(x.Closed)}`}</span>
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
        {list.data && list.data.length === 0 && <Empty>No incidents. One opens when a condition is met for its whole duration.</Empty>}
      </CardContent>
      <CardHeader>
        <CardTitle>Notification outbox</CardTitle>
      </CardHeader>
      {outbox.loading && !outbox.error && <Empty>Loading…</Empty>}
      {outbox.error && <Empty tone="error">{outbox.error}</Empty>}
      {outbox.data?.map((item) => (
        <details key={item.id}>
          <summary>{item.type} {item.recipient} <span className="font-mono text-faint">{when(item.time)}</span></summary>
          <JsonViewer value={item.payload} label={`${item.type} payload`} className="max-h-[320px] border-y bg-background" />
        </details>
      ))}
      {outbox.data?.length === 0 && <Empty>No notifications recorded.</Empty>}
    </Card>
  );
}
