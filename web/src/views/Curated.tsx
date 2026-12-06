// design-studio: local-stack / Console {"screen":"resource"}
// The actions some types have beside their fields: a subscription's
// messages, publishing to a topic, a secret's versions, a job's runs, a
// BigQuery dataset's queries, a table's rows and an alert policy's incidents.

import { CheckIcon, DownloadIcon, PlayIcon, PlusIcon, RefreshCwIcon, SendIcon } from "lucide-react";
import { useState } from "react";
import { api, gcp, useFetch } from "../api";
import { JsonField, JsonViewer, SqlField } from "@/components/code-editor";
import { useApp } from "../App";
import { type Field, type Row as BQRow, resultTable, rowCount } from "../lib/bigquery";
import type { Params } from "../lib/catalog";
import { clock, when } from "../lib/logs";
import { decodeText, encodeText, parsePairs } from "../lib/text";
import { Link, Loading, notify } from "../ui";

interface Received {
  ackId: string;
  deliveryAttempt?: number;
  message: { messageId: string; publishTime?: string; data?: string; attributes?: Record<string, string> };
}

/** Pull and ack a pull subscription's messages. */
export function Messages({ subscription }: { subscription: string }) {
  const [msgs, setMsgs] = useState<Received[] | null>(null);
  const [sel, setSel] = useState<Set<string>>(new Set());
  const pull = async () => {
    try {
      const res = await gcp<{ receivedMessages?: Received[] }>("pubsub", `${subscription}:pull`, "POST", { maxMessages: 20, returnImmediately: true });
      setMsgs(res.receivedMessages ?? []);
      setSel(new Set());
    } catch (e) {
      notify((e as Error).message, true);
    }
  };
  const ack = async () => {
    try {
      await gcp("pubsub", `${subscription}:acknowledge`, "POST", { ackIds: [...sel] });
      setMsgs((m) => (m ?? []).filter((x) => !sel.has(x.ackId)));
      notify(sel.size === 1 ? "Acked 1 message." : `Acked ${sel.size} messages.`);
      setSel(new Set());
    } catch (e) {
      notify((e as Error).message, true);
    }
  };
  return (
    <section className="panel">
      <div className="ph">
        <h2>Messages</h2>
        {sel.size > 0 && <span className="faint mono" style={{ fontSize: 11 }}>{sel.size} selected</span>}
        <span className="spacer"></span>
        <button className="btn" disabled={sel.size === 0} onClick={ack}>
          Ack
          <CheckIcon />
        </button>
        <button className="btn" onClick={pull}>
          Pull
          <DownloadIcon />
        </button>
      </div>
      <div className="scroll">
        {msgs === null && <div className="empty">Pull to see waiting messages. Messages you don't ack come back after the ack deadline.</div>}
        {msgs?.length === 0 && <div className="empty">No messages waiting.</div>}
        {msgs?.map((m) => {
          const on = sel.has(m.ackId);
          const text = m.message.data ? decodeText(m.message.data) : "";
          return (
            <div
              key={m.ackId}
              className={"msg" + (on ? " sel" : "")}
              onClick={() =>
                setSel((s) => {
                  const n = new Set(s);
                  if (on) n.delete(m.ackId);
                  else n.add(m.ackId);
                  return n;
                })
              }
            >
              <span className={"box" + (on ? " on" : "")} role="checkbox" aria-checked={on}>{on && <CheckIcon size={11} />}</span>
              <div style={{ minWidth: 0 }}>
                <div className="top2">
                  <span>{m.message.messageId}</span>
                  <span>{clock(m.message.publishTime)}</span>
                  <span className="spacer"></span>
                  {Object.entries(m.message.attributes ?? {}).map(([k, v]) => (
                    <span key={k} className="chip plain">{k}={v}</span>
                  ))}
                  {m.deliveryAttempt ? <span>attempt {m.deliveryAttempt}</span> : null}
                </div>
                <pre>{text ?? `(binary) ${m.message.data}`}</pre>
              </div>
            </div>
          );
        })}
      </div>
    </section>
  );
}

/** Publish a message to a topic. */
export function Publish({ topic }: { topic: string }) {
  const [data, setData] = useState('{\n  "hello": "world"\n}');
  const [attrs, setAttrs] = useState("");
  const [busy, setBusy] = useState(false);
  const publish = async () => {
    setBusy(true);
    try {
      const res = await gcp<{ messageIds: string[] }>("pubsub", `${topic}:publish`, "POST", { messages: [{ data: encodeText(data), attributes: parsePairs(attrs) }] });
      notify(`Published message ${res.messageIds[0]}.`);
    } catch (e) {
      notify((e as Error).message, true);
    } finally {
      setBusy(false);
    }
  };
  return (
    <section className="panel">
      <div className="ph">
        <h2>Publish a message</h2>
      </div>
      <div className="form scroll">
        <label className="field">
          <span className="label">data</span>
          <JsonField label="data" value={data} onChange={setData} />
        </label>
        <label className="field">
          <span className="label">attributes</span>
          <div className="input mono">
            <input value={attrs} onChange={(e) => setAttrs(e.target.value)} placeholder="region=eu, kind=order" />
          </div>
        </label>
        <button className="btn primary block" disabled={busy} onClick={publish}>
          Publish
          <SendIcon />
        </button>
      </div>
    </section>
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
    try {
      const v = await gcp<Version>("secretmanager", `/v1/${secret}:addVersion`, "POST", { payload: { data: encodeText(value) } });
      setValue("");
      notify(`Added version ${v.name.split("/").pop()}.`);
      list.reload();
    } catch (e) {
      notify((e as Error).message, true);
    }
  };
  const reveal = async (name: string) => {
    if (shown[name] !== undefined) {
      const { [name]: _, ...rest } = shown;
      setShown(rest);
      return;
    }
    try {
      const res = await gcp<{ payload: { data: string } }>("secretmanager", `/v1/${name}:access`);
      setShown({ ...shown, [name]: decodeText(res.payload.data) ?? `(binary) ${res.payload.data}` });
    } catch (e) {
      notify((e as Error).message, true);
    }
  };
  return (
    <section className="panel">
      <div className="ph">
        <h2>Versions</h2>
        <span className="meta">{versions.length}</span>
      </div>
      <div className="scroll">
        <Loading {...list} />
        {versions.map((v) => (
          <div key={v.name} className="msg" style={{ gridTemplateColumns: "minmax(0,1fr) auto", cursor: "default" }}>
            <div style={{ minWidth: 0 }}>
              <div className="top2">
                <span>version {v.name.split("/").pop()}</span>
                <span>{clock(v.createTime)}</span>
                <span className={`chip ${v.state === "ENABLED" ? "ok" : "plain"}`}>{v.state.toLowerCase()}</span>
              </div>
              {shown[v.name] !== undefined && <pre>{shown[v.name]}</pre>}
            </div>
            {v.state === "ENABLED" && (
              <button className="btn" onClick={() => reveal(v.name)}>{shown[v.name] !== undefined ? "Hide" : "Show value"}</button>
            )}
          </div>
        ))}
        {list.data && versions.length === 0 && <div className="empty">No versions yet.</div>}
      </div>
      <div className="foot" style={{ flexDirection: "column", alignItems: "stretch" }}>
        <label className="field">
          <span className="label">new version</span>
          <textarea className="area" style={{ minHeight: 64 }} value={value} onChange={(e) => setValue(e.target.value)} spellCheck={false} aria-label="New version's value" />
        </label>
        <button className="btn primary block" disabled={!value} onClick={add}>
          Add version
          <PlusIcon />
        </button>
      </div>
    </section>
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
  const run = async () => {
    try {
      await gcp("run", `/v2/${job}:run`, "POST", {});
      notify("Started an execution.");
      list.reload();
    } catch (e) {
      notify((e as Error).message, true);
    }
  };
  const id = job.split("/").pop()!;
  return (
    <section className="panel">
      <div className="ph">
        <h2>Executions</h2>
        <span className="spacer"></span>
        <button className="btn" onClick={list.reload} title="Refresh"><RefreshCwIcon /></button>
        <button className="btn primary" onClick={run}>
          Run
          <PlayIcon />
        </button>
      </div>
      <div className="table scroll calls">
        <Loading {...list} />
        {(list.data?.executions ?? []).map((x) => {
          const status = x.runningCount ? ["running", "info"] : x.failedCount ? ["failed", "bad"] : x.completionTime ? ["succeeded", "ok"] : ["starting", "plain"];
          const eid = x.name.split("/").pop()!;
          return (
            <Link key={x.name} className="tr click" to={{ page: "resource", scope, service: "run", type: "projects.locations.jobs.executions", id: eid, params: { ...params, jobsId: id }, tab: "" }}>
              <span className="mono faint">{clock(x.createTime)}</span>
              <span className="mono ell">{eid}</span>
              <span><span className={`chip ${status[1]}`}>{status[0]}</span></span>
              <span className="mono num r muted">{x.succeededCount ?? 0}/{x.taskCount ?? 0}</span>
            </Link>
          );
        })}
        {list.data && !list.data.executions?.length && <div className="empty">No executions yet.</div>}
      </div>
    </section>
  );
}

/** What a job's task printed. */
export function TaskLog({ task }: { task: string }) {
  const log = useFetch(() => api<string>(`task-log?task=${encodeURIComponent(task)}`), [task]);
  return (
    <section className="panel">
      <div className="ph"><h2>Task log</h2></div>
      <div className="entry scroll">{log.data ?? log.error ?? "Loading…"}</div>
    </section>
  );
}

/** A result's rows as a table. */
function Rows({ header, rows }: { header: string[]; rows: string[][] }) {
  const cols = { gridTemplateColumns: `repeat(${Math.max(header.length, 1)}, minmax(96px, 1fr))` };
  return (
    <div className="bqrows scroll">
      <div className="tr th" style={cols}>
        {header.map((h) => <span key={h} className="ell">{h}</span>)}
      </div>
      {rows.map((r, i) => (
        <div key={i} className="tr" style={cols}>
          {r.map((c, j) => <span key={j} className={"ell mono" + (c === "NULL" ? " faint" : "")} title={c}>{c}</span>)}
        </div>
      ))}
    </div>
  );
}

/** Run a query with a dataset as its default, and see the rows. */
export function Query({ project, dataset }: { project: string; dataset: string }) {
  const [sql, setSql] = useState("SELECT 1 AS answer");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const [result, setResult] = useState<{ header: string[]; rows: string[][]; total: string } | null>(null);
  const run = async () => {
    setBusy(true);
    setError("");
    try {
      const res = await gcp<{ schema?: { fields: Field[] }; rows?: BQRow[]; totalRows?: string; jobComplete?: boolean }>("bigquery", `/bigquery/v2/projects/${project}/queries`, "POST", {
        query: sql, useLegacySql: false, defaultDataset: { projectId: project, datasetId: dataset }, maxResults: 100,
      });
      setResult({ ...resultTable(res.schema?.fields, res.rows), total: res.totalRows ?? "0" });
    } catch (e) {
      setResult(null);
      setError((e as Error).message);
    } finally {
      setBusy(false);
    }
  };
  return (
    <section className="panel">
      <div className="ph">
        <h2>Query</h2>
        {result && <span className="meta">{rowCount(result.rows.length, result.total)}</span>}
      </div>
      <div className="form">
        <label className="field">
          <span className="label">GoogleSQL, with {dataset} as the default dataset</span>
          <SqlField label={`GoogleSQL, with ${dataset} as the default dataset`} value={sql} onChange={setSql} onSave={run} />
        </label>
        <button className="btn primary block" disabled={busy} onClick={run}>
          {busy ? "Running…" : "Run query"}
          <PlayIcon />
        </button>
        {error && <p className="err">{error}</p>}
      </div>
      {result && <Rows header={result.header} rows={result.rows} />}
    </section>
  );
}

/** A table's first rows. */
export function TableRows({ project, dataset, table, fields }: { project: string; dataset: string; table: string; fields: Field[] }) {
  const res = useFetch(() => gcp<{ rows?: BQRow[]; totalRows?: string }>("bigquery", `/bigquery/v2/projects/${project}/datasets/${dataset}/tables/${table}/data?maxResults=50`), [project, dataset, table]);
  const shown = res.data ? resultTable(fields, res.data.rows) : null;
  return (
    <section className="panel">
      <div className="ph">
        <h2>Rows</h2>
        {shown && <span className="meta">{rowCount(shown.rows.length, res.data?.totalRows)}</span>}
      </div>
      <Loading loading={res.loading} error={res.error} />
      {shown && shown.rows.length === 0 && <div className="empty">No rows yet. Stream rows in, or load them from Cloud Storage.</div>}
      {shown && shown.rows.length > 0 && <Rows header={shown.header} rows={shown.rows} />}
    </section>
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
    <section className="panel">
      <div className="ph">
        <h2>Incidents</h2>
        <span className="spacer"></span>
        <button className="btn" onClick={() => { list.reload(); outbox.reload(); }} title="Refresh"><RefreshCwIcon /></button>
      </div>
      <div className="table scroll">
        <Loading {...list} />
        {(list.data ?? []).map((x) => (
          <div key={x.ID} className="tr" style={{ gridTemplateColumns: "auto 1fr" }} title={x.Summary}>
            <span><span className={`chip ${x.State === "open" ? "bad" : "ok"}`}>{x.State}</span></span>
            <span className="ell">
              {x.Condition} <span className="mono faint">{x.State === "open" ? `since ${when(x.Opened)}` : `${when(x.Opened)} to ${when(x.Closed)}`}</span>
            </span>
          </div>
        ))}
        {list.data && list.data.length === 0 && <div className="empty">No incidents. One opens when a condition is met for its whole duration.</div>}
      </div>
      <div className="ph"><h2>Notification outbox</h2></div>
      <Loading {...outbox} />
      {outbox.data?.map((item) => (
        <details key={item.id}>
          <summary>{item.type} {item.recipient} <span className="mono faint">{when(item.time)}</span></summary>
          <JsonViewer value={item.payload} label={`${item.type} payload`} className="max-h-[320px] border-y bg-background" />
        </details>
      ))}
      {outbox.data?.length === 0 && <div className="empty">No notifications recorded.</div>}
    </section>
  );
}
