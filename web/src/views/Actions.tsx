// design-studio: local-stack / Console {"screen":"resource"}
// design-studio: local-stack / Console {"screen":"aws-invoke"}
// The actions an AWS resource has beside its fields: upload and download
// objects, send and receive queue messages, publish, put and get values, scan
// and change table items, invoke a function, put a Firehose record. Each one
// is a service operation, run as the account and region the console is in.

import { CheckIcon, DownloadIcon, PlayIcon, PlusIcon, RefreshCwIcon, SendIcon, Trash2Icon, UploadIcon } from "lucide-react";
import { useEffect, useState, type ReactNode } from "react";
import { awsCall, useFetch } from "../api";
import { JsonField, JsonViewer } from "@/components/code-editor";
import { Input } from "@/components/ui/input";
import { useApp } from "../App";
import { dynamoValue, fromBase64, invokeInput, invokeResult, itemColumns, itemKey, parseObject, putRecordInput, sampleEvent, shardIteratorInput, streamRecords, toBase64, type Invoked, type SampleKind, type StreamRecord } from "../lib/actions";
import type { Params, Type } from "../lib/catalog";
import type { Obj } from "../lib/edit";
import { clock } from "../lib/logs";
import { encodeText } from "../lib/text";
import { Link, Loading, Seg, notify } from "../ui";

/** The types that have an action panel. */
const withActions = new Set(["s3/buckets", "s3/objects", "sqs/queues", "sns/topics", "secretsmanager/secrets", "ssm/parameters", "dynamodb/tables", "lambda/functions", "firehose/streams", "kinesis/streams"]);

export function hasActions(service: string, typeKey: string): boolean {
  return withActions.has(`${service}/${typeKey}`);
}

/** The log group a resource writes to, if it does: a function's, or the
 *  group itself, or a stream's group. */
export function awsLogGroup(service: string, t: Type, params: Params): string {
  if (service === "lambda" && t.key === "functions") return `/aws/lambda/${params.FunctionName}`;
  if (service === "logs" && t.key === "groups") return params.logGroupName ?? "";
  if (service === "logs" && t.key === "streams") return params.logGroupName ?? "";
  return "";
}

/** Runs an operation as the console's account and region. */
function useAws() {
  const { scope } = useApp();
  if (scope.cloud !== "aws") throw new Error("These actions are for AWS.");
  const run = <T,>(service: string, op: string, body: Obj): Promise<T> => awsCall<T>(scope, service, op, body);
  /** Runs one, toasting its error. */
  const attempt = async <T,>(service: string, op: string, body: Obj): Promise<T | undefined> => {
    try {
      return await run<T>(service, op, body);
    } catch (e) {
      notify((e as Error).message, true);
      return undefined;
    }
  };
  return { scope, run, attempt };
}

export function Actions({ service, type: t, params, item }: { service: string; type: Type; params: Params; item: Obj }) {
  switch (`${service}/${t.key}`) {
    case "s3/buckets":
      return <Upload bucket={params.Bucket} />;
    case "s3/objects":
      return <Download bucket={params.Bucket} keyName={params.Key} />;
    case "sqs/queues":
      return (
        <>
          <Send queue={params.QueueUrl} />
          <Receive queue={params.QueueUrl} />
        </>
      );
    case "sns/topics":
      return <PublishMessage topic={params.TopicArn} />;
    case "secretsmanager/secrets":
      return <SecretValue secret={params.SecretId} />;
    case "ssm/parameters":
      return <ParameterValue name={params.Name} type={String(item.Type ?? "String")} />;
    case "dynamodb/tables":
      return <Items table={params.TableName} keySchema={item.KeySchema as { AttributeName: string }[] | undefined} />;
    case "lambda/functions":
      return <InvokeFunction name={params.FunctionName} />;
    case "firehose/streams":
      return <PutRecord stream={params.DeliveryStreamName} />;
    case "kinesis/streams":
      return (
        <>
          <PutStreamRecord stream={params.StreamName} />
          <StreamRecords stream={params.StreamName} />
        </>
      );
  }
  return null;
}

function Panel({ title, tools, children }: { title: string; tools?: ReactNode; children: ReactNode }) {
  return (
    <section className="panel">
      <div className="ph">
        <h2>{title}</h2>
        <span className="spacer"></span>
        {tools}
      </div>
      {children}
    </section>
  );
}

/** A text box. json highlights it as JSON; "strict" also underlines syntax
 *  errors, for a value the API takes only as JSON. */
function Area({ label, value, onChange, rows, json }: { label: string; value: string; onChange: (v: string) => void; rows?: number; json?: boolean | "strict" }) {
  return (
    <label className="field">
      <span className="label">{label}</span>
      {json ? (
        <JsonField label={label} value={value} onChange={onChange} parseErrors={json === "strict"} />
      ) : (
        <textarea className="area" aria-label={label} rows={rows} value={value} onChange={(e) => onChange(e.target.value)} spellCheck={false} />
      )}
    </label>
  );
}

function Text({ label, value, onChange, placeholder }: { label: string; value: string; onChange: (v: string) => void; placeholder?: string }) {
  return (
    <label className="field">
      <span className="label">{label}</span>
      <div className="input mono">
        <input aria-label={label} value={value} placeholder={placeholder} onChange={(e) => onChange(e.target.value)} />
      </div>
    </label>
  );
}

/** Upload a file as an object. */
function Upload({ bucket }: { bucket: string }) {
  const { attempt } = useAws();
  const { scope } = useApp();
  const [file, setFile] = useState<File | null>(null);
  const [key, setKey] = useState("");
  const [busy, setBusy] = useState(false);
  const name = key || file?.name || "";
  const upload = async () => {
    if (!file) return;
    setBusy(true);
    const body = toBase64(new Uint8Array(await file.arrayBuffer()));
    const out = await attempt("s3", "PutObject", { Bucket: bucket, Key: name, Body: body, ContentType: file.type });
    setBusy(false);
    if (out) notify(`Uploaded ${name}.`);
  };
  return (
    <Panel title="Upload an object">
      <div className="form scroll">
        <label className="field">
          <span className="label">file</span>
          <Input type="file" aria-label="File to upload" onChange={(e) => setFile(e.target.files?.[0] ?? null)} />
        </label>
        <Text label="key" value={key} onChange={setKey} placeholder={file?.name ?? "folder/name.txt"} />
        <button className="btn primary block" disabled={!file || busy} onClick={upload}>
          Upload
          <UploadIcon />
        </button>
        <Link to={{ page: "list", scope, service: "s3", type: "objects", params: { Bucket: bucket } }} className="link">See the objects</Link>
      </div>
    </Panel>
  );
}

/** Download an object as a file. */
function Download({ bucket, keyName }: { bucket: string; keyName: string }) {
  const { attempt } = useAws();
  const [busy, setBusy] = useState(false);
  const download = async () => {
    setBusy(true);
    const out = await attempt<{ Body: string; ContentType?: string }>("s3", "GetObject", { Bucket: bucket, Key: keyName });
    setBusy(false);
    if (!out) return;
    const url = URL.createObjectURL(new Blob([fromBase64(out.Body) as BlobPart], { type: out.ContentType || "application/octet-stream" }));
    const a = document.createElement("a");
    a.href = url;
    a.download = keyName.split("/").pop() || "object";
    a.click();
    URL.revokeObjectURL(url);
  };
  return (
    <Panel title="Download">
      <div className="form">
        <button className="btn primary block" disabled={busy} onClick={download}>
          Download
          <DownloadIcon />
        </button>
      </div>
    </Panel>
  );
}

/** Send a message to a queue. */
function Send({ queue }: { queue: string }) {
  const { attempt } = useAws();
  const [body, setBody] = useState('{\n  "hello": "world"\n}');
  const [group, setGroup] = useState("");
  const [busy, setBusy] = useState(false);
  const send = async () => {
    setBusy(true);
    const out = await attempt<{ MessageId: string }>("sqs", "SendMessage", { QueueUrl: queue, MessageBody: body, ...(group ? { MessageGroupId: group } : {}) });
    setBusy(false);
    if (out) notify(`Sent message ${out.MessageId}.`);
  };
  return (
    <Panel title="Send a message">
      <div className="form scroll">
        <Area label="message body" value={body} onChange={setBody} json />
        <Text label="message group (FIFO queues)" value={group} onChange={setGroup} />
        <button className="btn primary block" disabled={busy} onClick={send}>
          Send
          <SendIcon />
        </button>
      </div>
    </Panel>
  );
}

interface QueueMessage {
  MessageId: string;
  ReceiptHandle: string;
  Body: string;
  Attributes?: Record<string, string>;
}

/** Receive up to ten messages without hiding them from other readers, and
 *  delete the ones picked. */
function Receive({ queue }: { queue: string }) {
  const { attempt } = useAws();
  const [msgs, setMsgs] = useState<QueueMessage[] | null>(null);
  const [sel, setSel] = useState<Set<string>>(new Set());
  const receive = async () => {
    const out = await attempt<{ Messages?: QueueMessage[] }>("sqs", "ReceiveMessage", { QueueUrl: queue, MaxNumberOfMessages: 10, VisibilityTimeout: 0, WaitTimeSeconds: 0, MessageSystemAttributeNames: ["All"] });
    if (!out) return;
    setMsgs(out.Messages ?? []);
    setSel(new Set());
  };
  const remove = async () => {
    const gone = new Set<string>();
    for (const m of msgs ?? []) {
      if (!sel.has(m.ReceiptHandle)) continue;
      if (await attempt("sqs", "DeleteMessage", { QueueUrl: queue, ReceiptHandle: m.ReceiptHandle })) gone.add(m.ReceiptHandle);
    }
    setMsgs((ms) => (ms ?? []).filter((m) => !gone.has(m.ReceiptHandle)));
    setSel(new Set());
    if (gone.size) notify(gone.size === 1 ? "Deleted 1 message." : `Deleted ${gone.size} messages.`);
  };
  return (
    <Panel
      title="Messages"
      tools={
        <>
          {sel.size > 0 && <span className="faint mono" style={{ fontSize: 11 }}>{sel.size} selected</span>}
          <button className="btn danger" disabled={sel.size === 0} onClick={remove}>
            Delete
            <Trash2Icon />
          </button>
          <button className="btn" onClick={receive}>
            Receive
            <DownloadIcon />
          </button>
        </>
      }
    >
      <div className="scroll">
        {msgs === null && <div className="empty">Receive to see waiting messages. They stay in the queue until you delete them.</div>}
        {msgs?.length === 0 && <div className="empty">No messages waiting.</div>}
        {msgs?.map((m) => {
          const on = sel.has(m.ReceiptHandle);
          return (
            <div
              key={m.MessageId}
              className={"msg" + (on ? " sel" : "")}
              onClick={() =>
                setSel((s) => {
                  const n = new Set(s);
                  if (on) n.delete(m.ReceiptHandle);
                  else n.add(m.ReceiptHandle);
                  return n;
                })
              }
            >
              <span className={"box" + (on ? " on" : "")} role="checkbox" aria-checked={on}>{on && <CheckIcon size={11} />}</span>
              <div style={{ minWidth: 0 }}>
                <div className="top2">
                  <span>{m.MessageId}</span>
                  <span className="spacer"></span>
                  {m.Attributes?.ApproximateReceiveCount && <span>received {m.Attributes.ApproximateReceiveCount}×</span>}
                </div>
                <pre>{m.Body}</pre>
              </div>
            </div>
          );
        })}
      </div>
    </Panel>
  );
}

/** Publish a message to a topic. */
function PublishMessage({ topic }: { topic: string }) {
  const { attempt } = useAws();
  const [message, setMessage] = useState('{\n  "hello": "world"\n}');
  const [subject, setSubject] = useState("");
  const [busy, setBusy] = useState(false);
  const publish = async () => {
    setBusy(true);
    const out = await attempt<{ MessageId: string }>("sns", "Publish", { TopicArn: topic, Message: message, ...(subject ? { Subject: subject } : {}) });
    setBusy(false);
    if (out) notify(`Published message ${out.MessageId}.`);
  };
  return (
    <Panel title="Publish a message">
      <div className="form scroll">
        <Area label="message" value={message} onChange={setMessage} json />
        <Text label="subject" value={subject} onChange={setSubject} />
        <button className="btn primary block" disabled={busy} onClick={publish}>
          Publish
          <SendIcon />
        </button>
      </div>
    </Panel>
  );
}

/** Read a secret's current value, or put a new one. */
function SecretValue({ secret }: { secret: string }) {
  const { attempt } = useAws();
  const [value, setValue] = useState<string | null>(null);
  const [next, setNext] = useState("");
  const get = async () => {
    const out = await attempt<{ SecretString?: string }>("secretsmanager", "GetSecretValue", { SecretId: secret });
    if (out) setValue(out.SecretString ?? "(binary)");
  };
  const put = async () => {
    if (await attempt("secretsmanager", "PutSecretValue", { SecretId: secret, SecretString: next })) {
      notify("Saved a new version.");
      setNext("");
      setValue(null);
    }
  };
  return (
    <Panel title="Value" tools={<button className="btn" onClick={get}>Get value<DownloadIcon /></button>}>
      <div className="form scroll">
        {value !== null && <pre className="entry" aria-label="Secret value">{value}</pre>}
        <Area label="new value" value={next} onChange={setNext} rows={3} />
        <button className="btn primary block" disabled={next === ""} onClick={put}>
          Save value
          <UploadIcon />
        </button>
      </div>
    </Panel>
  );
}

/** Read a parameter's value (decrypted, for a SecureString), or set a new one. */
function ParameterValue({ name, type }: { name: string; type: string }) {
  const { attempt } = useAws();
  const [value, setValue] = useState<string | null>(null);
  const [next, setNext] = useState("");
  const get = async () => {
    const out = await attempt<{ Parameter?: { Value?: string } }>("ssm", "GetParameter", { Name: name, WithDecryption: true });
    if (out) setValue(out.Parameter?.Value ?? "");
  };
  const put = async () => {
    if (await attempt("ssm", "PutParameter", { Name: name, Value: next, Type: type, Overwrite: true })) {
      notify("Saved the value.");
      setNext("");
      setValue(null);
    }
  };
  return (
    <Panel title="Value" tools={<button className="btn" onClick={get}>Get value<DownloadIcon /></button>}>
      <div className="form scroll">
        {value !== null && <pre className="entry" aria-label="Parameter value">{value}</pre>}
        <Area label="new value" value={next} onChange={setNext} rows={3} />
        <button className="btn primary block" disabled={next === ""} onClick={put}>
          Save value
          <UploadIcon />
        </button>
      </div>
    </Panel>
  );
}

/** A table's items: scan the first 25, add one, delete the ones picked. */
function Items({ table, keySchema }: { table: string; keySchema?: { AttributeName: string }[] }) {
  const { scope, run, attempt } = useAws();
  const items = useFetch(() => run<{ Items?: Obj[]; Count?: number }>("dynamodb", "Scan", { TableName: table, Limit: 25 }), [table, JSON.stringify(scope)]);
  const [sel, setSel] = useState<Set<number>>(new Set());
  const [draft, setDraft] = useState('{\n  "id": { "S": "1" }\n}');
  const rows = items.data?.Items ?? [];
  const cols = itemColumns(keySchema, rows);
  useEffect(() => setSel(new Set()), [items.data]);
  const add = async () => {
    const parsed = parseObject(draft);
    if (!parsed.value) {
      notify(parsed.error ?? "That isn't JSON.", true);
      return;
    }
    if (await attempt("dynamodb", "PutItem", { TableName: table, Item: parsed.value })) {
      notify("Saved the item.");
      items.reload();
    }
  };
  const remove = async () => {
    for (const i of sel) await attempt("dynamodb", "DeleteItem", { TableName: table, Key: itemKey(keySchema, rows[i]) });
    notify(sel.size === 1 ? "Deleted 1 item." : `Deleted ${sel.size} items.`);
    items.reload();
  };
  const grid = `14px ${cols.map(() => "minmax(0,1fr)").join(" ")}`;
  return (
    <>
      <Panel
        title="Items"
        tools={
          <>
            <span className="faint mono" style={{ fontSize: 11 }}>first 25 items</span>
            <button className="btn danger" disabled={sel.size === 0} onClick={remove}>
              Delete
              <Trash2Icon />
            </button>
            <button className="btn" onClick={items.reload} title="Refresh">
              <RefreshCwIcon />
            </button>
          </>
        }
      >
        <div className="table scroll">
          <Loading {...items} />
          {rows.length > 0 && (
            <div className="tr th" style={{ gridTemplateColumns: grid }}>
              <span></span>
              {cols.map((c) => <span key={c} className="ell">{c}</span>)}
            </div>
          )}
          {rows.map((r, i) => (
            <div key={i} className={"tr click" + (sel.has(i) ? " sel" : "")} style={{ gridTemplateColumns: grid }} onClick={() => setSel((s) => { const n = new Set(s); if (n.has(i)) n.delete(i); else n.add(i); return n; })}>
              <span className={"box" + (sel.has(i) ? " on" : "")} role="checkbox" aria-checked={sel.has(i)}>{sel.has(i) && <CheckIcon size={11} />}</span>
              {cols.map((c) => <span key={c} className="mono ell">{dynamoValue(r[c])}</span>)}
            </div>
          ))}
          {items.data && rows.length === 0 && <div className="empty">No items in {table}.</div>}
        </div>
      </Panel>
      <Panel title="Add or replace an item">
        <div className="form scroll">
          <Area label="item" value={draft} onChange={setDraft} json="strict" />
          <p className="note">Write the attributes with their types, as DynamoDB JSON: {"{"}"id": {"{"}"S": "1"{"}"}{"}"}.</p>
          <button className="btn primary block" onClick={add}>
            Save item
            <PlusIcon />
          </button>
        </div>
      </Panel>
    </>
  );
}

const samples: [SampleKind | "own", string][] = [["own", "Your event"], ["s3", "S3"], ["sqs", "SQS"], ["events", "EventBridge"]];

/** Invoke a function with an event, and show what it returned and logged. */
function InvokeFunction({ name }: { name: string }) {
  const { scope, attempt } = useAws();
  const [kind, setKind] = useState<SampleKind | "own">("own");
  const [event, setEvent] = useState("{}");
  const [busy, setBusy] = useState(false);
  const [result, setResult] = useState<Invoked | null>(null);
  const pick = (k: SampleKind | "own") => {
    setKind(k);
    if (k !== "own" && scope.cloud === "aws") setEvent(sampleEvent(k, scope.account, scope.region, new Date()));
  };
  const invoke = async () => {
    let input: Obj;
    try {
      input = invokeInput(name, event);
    } catch (e) {
      notify((e as Error).message, true);
      return;
    }
    setBusy(true);
    const out = await attempt<Obj>("lambda", "Invoke", input);
    setBusy(false);
    if (out) setResult(invokeResult(out));
  };
  return (
    <Panel title="Invoke" tools={<Seg options={samples} value={kind} onChange={pick} />}>
      <div className="form scroll">
        <Area label="event" value={event} onChange={(v) => { setEvent(v); setKind("own"); }} json="strict" />
        <button className="btn primary block" disabled={busy} onClick={invoke}>
          Invoke
          <PlayIcon />
        </button>
        {result && (
          <div className="stack">
            <div>
              <span className={`chip ${result.error ? "bad" : "ok"}`}>{result.error ? result.error : `status ${result.status}`}</span>
            </div>
            <JsonViewer value={result.payload} label="Function result" className="max-h-[320px] rounded-lg border bg-background" />
            {result.logs.length > 0 && (
              <div aria-label="Function log">
                {result.logs.map((l, i) => (
                  <div key={i} className="log">
                    <span className="t">{i === 0 ? clock(new Date().toISOString()) : ""}</span>
                    <span className="ell">{l}</span>
                  </div>
                ))}
              </div>
            )}
          </div>
        )}
      </div>
    </Panel>
  );
}

/** Put one record on a delivery stream. */
function PutRecord({ stream }: { stream: string }) {
  const { attempt } = useAws();
  const [data, setData] = useState('{"hello":"world"}\n');
  const [busy, setBusy] = useState(false);
  const put = async () => {
    setBusy(true);
    const out = await attempt<{ RecordId: string }>("firehose", "PutRecord", { DeliveryStreamName: stream, Record: { Data: encodeText(data) } });
    setBusy(false);
    if (out) notify(`Sent record ${out.RecordId}.`);
  };
  return (
    <Panel title="Send a record">
      <div className="form scroll">
        <Area label="data" value={data} onChange={setData} />
        <button className="btn primary block" disabled={busy} onClick={put}>
          Send record
          <SendIcon />
        </button>
      </div>
    </Panel>
  );
}

/** Put one record on a Kinesis stream. */
function PutStreamRecord({ stream }: { stream: string }) {
  const { attempt } = useAws();
  const [key, setKey] = useState("");
  const [data, setData] = useState('{"hello":"world"}');
  const [busy, setBusy] = useState(false);
  const put = async () => {
    setBusy(true);
    const out = await attempt<{ ShardId: string }>("kinesis", "PutRecord", putRecordInput(stream, key, data));
    setBusy(false);
    if (out) notify(`Sent record to ${out.ShardId}.`);
  };
  return (
    <Panel title="Send a record">
      <div className="form scroll">
        <Text label="partition key" value={key} onChange={setKey} placeholder="orders-42" />
        <Area label="data" value={data} onChange={setData} />
        <button className="btn primary block" disabled={busy || key === ""} onClick={put}>
          Send record
          <SendIcon />
        </button>
      </div>
    </Panel>
  );
}

/** Read the records a stream holds, shard by shard (the first ten), from the
 *  oldest one kept. */
function StreamRecords({ stream }: { stream: string }) {
  const { run } = useAws();
  const [rows, setRows] = useState<StreamRecord[] | null>(null);
  const read = async () => {
    try {
      const shards = await run<{ Shards?: { ShardId: string }[] }>("kinesis", "ListShards", { StreamName: stream });
      const all: StreamRecord[] = [];
      for (const { ShardId } of (shards.Shards ?? []).slice(0, 10)) {
        const it = await run<{ ShardIterator: string }>("kinesis", "GetShardIterator", shardIteratorInput(stream, ShardId));
        const out = await run<Obj>("kinesis", "GetRecords", { ShardIterator: it.ShardIterator, Limit: 25 });
        all.push(...streamRecords(ShardId, out));
      }
      setRows(all);
    } catch (e) {
      notify((e as Error).message, true);
    }
  };
  return (
    <Panel
      title="Records"
      tools={
        <button className="btn" onClick={read}>
          Read
          <DownloadIcon />
        </button>
      }
    >
      <div className="scroll">
        {rows === null && <div className="empty">Read to see the records in this stream.</div>}
        {rows?.length === 0 && <div className="empty">This stream has no records.</div>}
        {rows?.map((r) => (
          <div key={r.shard + r.sequence} className="msg">
            <div style={{ minWidth: 0 }}>
              <div className="top2">
                <span>{r.key}</span>
                <span className="spacer"></span>
                <span>{r.shard}</span>
              </div>
              <pre>{r.data}</pre>
            </div>
          </div>
        ))}
      </div>
    </Panel>
  );
}
