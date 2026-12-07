// design-studio: local-stack / Console {"screen":"resource"}
// design-studio: local-stack / Console {"screen":"aws-invoke"}
// design-studio: local-stack / Console {"screen":"aws-object-preview"}
// The actions an AWS resource has beside its fields: upload and download
// objects, send and receive queue messages, publish, put and get values, scan
// and change table items, invoke a function, put a Firehose record. Each one
// is a service operation, run as the account and region the console is in.

import { DownloadIcon, PlayIcon, PlusIcon, RefreshCwIcon, SendIcon, Trash2Icon, UploadIcon } from "lucide-react";
import { useCallback, useEffect, useState } from "react";
import { awsCall, useFetch } from "../api";
import { JsonField, JsonViewer } from "@/components/code-editor";
import { LogLine } from "@/components/log-line";
import { MessageCard } from "@/components/message-card";
import { ObjectPreview } from "@/components/object-preview";
import { RowCheckbox } from "@/components/row-checkbox";
import { Segmented } from "@/components/segmented";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardAction, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Empty } from "@/components/ui/empty";
import { Field, FieldGroup, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { Textarea } from "@/components/ui/textarea";
import { ValueEditor } from "@/components/value-editor";
import { saveFile } from "@/lib/download";
import { previewKind, S3_PREVIEW_MAX_BYTES, TEXT_PREVIEW_MAX_BYTES } from "@/lib/preview";
import { attempt, useRun } from "@/lib/run";
import { useSelection } from "@/lib/selection";
import { useApp } from "../App";
import { dynamoValue, fromBase64, invokeInput, invokeResult, itemColumns, itemKey, parseObject, putRecordInput, sampleEvent, shardIteratorInput, streamRecords, toBase64, type Invoked, type SampleKind, type StreamRecord } from "../lib/actions";
import type { Params, Type } from "../lib/catalog";
import type { Obj } from "../lib/edit";
import { clock, when } from "../lib/logs";
import { encodeText } from "../lib/text";
import { Link, notify } from "../ui";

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
  return { scope, run };
}

export function Actions({ service, type: t, params, item }: { service: string; type: Type; params: Params; item: Obj }) {
  switch (`${service}/${t.key}`) {
    case "s3/buckets":
      return <Upload bucket={params.Bucket} />;
    case "s3/objects":
      return <S3Object bucket={params.Bucket} keyName={params.Key} item={item} />;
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

/** Upload a file as an object. */
function Upload({ bucket }: { bucket: string }) {
  const { scope, run: call } = useAws();
  const { run, busy } = useRun();
  const [file, setFile] = useState<File | null>(null);
  const [key, setKey] = useState("");
  const name = key || file?.name || "";
  const upload = async () => {
    if (!file) return;
    const out = await run(async () => call("s3", "PutObject", { Bucket: bucket, Key: name, Body: toBase64(new Uint8Array(await file.arrayBuffer())), ContentType: file.type }));
    if (out) notify(`Uploaded ${name}.`);
  };
  return (
    <Card>
      <CardHeader>
        <CardTitle>Upload an object</CardTitle>
      </CardHeader>
      <CardContent className="p-4">
        <FieldGroup>
          <Field>
            <FieldLabel htmlFor="upload-file">file</FieldLabel>
            <Input id="upload-file" type="file" aria-label="File to upload" onChange={(e) => setFile(e.target.files?.[0] ?? null)} />
          </Field>
          <Field>
            <FieldLabel htmlFor="upload-key">key</FieldLabel>
            <Input id="upload-key" className="font-mono" value={key} placeholder={file?.name ?? "folder/name.txt"} onChange={(e) => setKey(e.target.value)} />
          </Field>
          <Button variant="default" size="block" disabled={!file || busy} onClick={upload}>
            Upload
            <UploadIcon data-icon="inline-end" />
          </Button>
          <Link to={{ page: "list", scope, service: "s3", type: "objects", params: { Bucket: bucket } }} className="text-center text-sm text-muted-foreground">See the objects</Link>
        </FieldGroup>
      </CardContent>
    </Card>
  );
}

function S3Object({ bucket, keyName, item }: { bucket: string; keyName: string; item: Obj }) {
  const { scope: { account, region }, run: call } = useAws();
  const { run, busy } = useRun();
  const size = Number(item.ContentLength ?? item.Size);
  const contentType = typeof item.ContentType === "string" ? item.ContentType : undefined;
  const version = typeof item.VersionId === "string" ? item.VersionId : undefined;
  const lastModified = typeof item.LastModified === "string" ? when(item.LastModified) : undefined;
  const etag = typeof item.ETag === "string" ? item.ETag : undefined;
  const storageClass = typeof item.StorageClass === "string" ? item.StorageClass : undefined;
  const kind = Number.isFinite(size) ? previewKind(contentType, keyName, size, {
    text: TEXT_PREVIEW_MAX_BYTES, any: S3_PREVIEW_MAX_BYTES,
  }) : "none";
  const load = useCallback(async () => {
    const out = await awsCall<{ Body: string }>({ cloud: "aws", account, region }, "s3", "GetObject", {
      Bucket: bucket, Key: keyName, ...(version ? { VersionId: version } : {}),
    });
    return fromBase64(out.Body).buffer as ArrayBuffer;
  }, [account, region, bucket, keyName, version]);
  const download = async () => {
    const out = await run(() => call<{ Body: string; ContentType?: string }>("s3", "GetObject", { Bucket: bucket, Key: keyName }));
    if (out) saveFile(fromBase64(out.Body) as BlobPart, keyName.split("/").pop() || "object", out.ContentType || "application/octet-stream");
  };

  return (
    <>
      <Card className="h-96">
        <CardHeader>
          <CardTitle>Preview</CardTitle>
        </CardHeader>
        <ObjectPreview key={JSON.stringify([account, region, bucket, keyName, version, etag, size, contentType])}
          name={keyName} contentType={contentType} size={size} kind={kind} load={load}
          meta={[["last modified", lastModified], ["etag", etag], ["storage class", storageClass]]}
          maxBytes={size > S3_PREVIEW_MAX_BYTES ? S3_PREVIEW_MAX_BYTES : TEXT_PREVIEW_MAX_BYTES}
          onDownload={download} downloading={busy} />
      </Card>
      <Card>
        <CardHeader>
          <CardTitle>Download</CardTitle>
        </CardHeader>
        <div className="p-4">
          <Button variant="default" size="block" disabled={busy} onClick={download}>
            Download
            <DownloadIcon data-icon="inline-end" />
          </Button>
        </div>
      </Card>
    </>
  );
}

/** Send a message to a queue. */
function Send({ queue }: { queue: string }) {
  const { run: call } = useAws();
  const { run, busy } = useRun();
  const [body, setBody] = useState('{\n  "hello": "world"\n}');
  const [group, setGroup] = useState("");
  const send = async () => {
    const out = await run(() => call<{ MessageId: string }>("sqs", "SendMessage", { QueueUrl: queue, MessageBody: body, ...(group ? { MessageGroupId: group } : {}) }));
    if (out) notify(`Sent message ${out.MessageId}.`);
  };
  return (
    <Card>
      <CardHeader>
        <CardTitle>Send a message</CardTitle>
      </CardHeader>
      <CardContent className="p-4">
        <FieldGroup>
          <Field>
            <FieldLabel>message body</FieldLabel>
            <JsonField label="message body" value={body} onChange={setBody} />
          </Field>
          <Field>
            <FieldLabel htmlFor="send-group">message group (FIFO queues)</FieldLabel>
            <Input id="send-group" className="font-mono" value={group} onChange={(e) => setGroup(e.target.value)} />
          </Field>
          <Button variant="default" size="block" disabled={busy} onClick={send}>
            Send
            <SendIcon data-icon="inline-end" />
          </Button>
        </FieldGroup>
      </CardContent>
    </Card>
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
  const { run: call } = useAws();
  const [msgs, setMsgs] = useState<QueueMessage[] | null>(null);
  const { sel, toggle, clear } = useSelection<string>();
  const receive = async () => {
    const out = await attempt(() => call<{ Messages?: QueueMessage[] }>("sqs", "ReceiveMessage", { QueueUrl: queue, MaxNumberOfMessages: 10, VisibilityTimeout: 0, WaitTimeSeconds: 0, MessageSystemAttributeNames: ["All"] }));
    if (!out) return;
    setMsgs(out.Messages ?? []);
    clear();
  };
  const remove = async () => {
    const gone = new Set<string>();
    for (const m of msgs ?? []) {
      if (!sel.has(m.ReceiptHandle)) continue;
      if (await attempt(() => call("sqs", "DeleteMessage", { QueueUrl: queue, ReceiptHandle: m.ReceiptHandle }))) gone.add(m.ReceiptHandle);
    }
    setMsgs((ms) => (ms ?? []).filter((m) => !gone.has(m.ReceiptHandle)));
    clear();
    if (gone.size) notify(gone.size === 1 ? "Deleted 1 message." : `Deleted ${gone.size} messages.`);
  };
  return (
    <Card>
      <CardHeader>
        <CardTitle>Messages</CardTitle>
        <CardAction>
          {sel.size > 0 && <CardDescription>{sel.size} selected</CardDescription>}
          <Button variant="destructive" disabled={sel.size === 0} onClick={remove}>
            Delete
            <Trash2Icon data-icon="inline-end" />
          </Button>
          <Button onClick={receive}>
            Receive
            <DownloadIcon data-icon="inline-end" />
          </Button>
        </CardAction>
      </CardHeader>
      <CardContent>
        {msgs === null && <Empty>Receive to see waiting messages. They stay in the queue until you delete them.</Empty>}
        {msgs?.length === 0 && <Empty>No messages waiting.</Empty>}
        {msgs?.map((m) => (
          <MessageCard
            key={m.MessageId}
            pick={{ checked: sel.has(m.ReceiptHandle), onToggle: () => toggle(m.ReceiptHandle), label: `Select message ${m.MessageId}` }}
            meta={
              <>
                <span>{m.MessageId}</span>
                <span className="flex-1" />
                {m.Attributes?.ApproximateReceiveCount && <span>received {m.Attributes.ApproximateReceiveCount}×</span>}
              </>
            }
          >
            {m.Body}
          </MessageCard>
        ))}
      </CardContent>
    </Card>
  );
}

/** Publish a message to a topic. */
function PublishMessage({ topic }: { topic: string }) {
  const { run: call } = useAws();
  const { run, busy } = useRun();
  const [message, setMessage] = useState('{\n  "hello": "world"\n}');
  const [subject, setSubject] = useState("");
  const publish = async () => {
    const out = await run(() => call<{ MessageId: string }>("sns", "Publish", { TopicArn: topic, Message: message, ...(subject ? { Subject: subject } : {}) }));
    if (out) notify(`Published message ${out.MessageId}.`);
  };
  return (
    <Card>
      <CardHeader>
        <CardTitle>Publish a message</CardTitle>
      </CardHeader>
      <CardContent className="p-4">
        <FieldGroup>
          <Field>
            <FieldLabel>message</FieldLabel>
            <JsonField label="message" value={message} onChange={setMessage} />
          </Field>
          <Field>
            <FieldLabel htmlFor="publish-subject">subject</FieldLabel>
            <Input id="publish-subject" className="font-mono" value={subject} onChange={(e) => setSubject(e.target.value)} />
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

/** Read a secret's current value, or put a new one. */
function SecretValue({ secret }: { secret: string }) {
  const { run: call } = useAws();
  return (
    <ValueEditor
      valueLabel="Secret value"
      savedMessage="Saved a new version."
      read={async () => (await call<{ SecretString?: string }>("secretsmanager", "GetSecretValue", { SecretId: secret })).SecretString ?? "(binary)"}
      write={async (value) => {
        await call("secretsmanager", "PutSecretValue", { SecretId: secret, SecretString: value });
      }}
    />
  );
}

/** Read a parameter's value (decrypted, for a SecureString), or set a new one. */
function ParameterValue({ name, type }: { name: string; type: string }) {
  const { run: call } = useAws();
  return (
    <ValueEditor
      valueLabel="Parameter value"
      savedMessage="Saved the value."
      read={async () => (await call<{ Parameter?: { Value?: string } }>("ssm", "GetParameter", { Name: name, WithDecryption: true })).Parameter?.Value ?? ""}
      write={async (value) => {
        await call("ssm", "PutParameter", { Name: name, Value: value, Type: type, Overwrite: true });
      }}
    />
  );
}

/** A table's items: scan the first 25, add one, delete the ones picked. */
function Items({ table, keySchema }: { table: string; keySchema?: { AttributeName: string }[] }) {
  const { scope, run: call } = useAws();
  const items = useFetch(() => call<{ Items?: Obj[]; Count?: number }>("dynamodb", "Scan", { TableName: table, Limit: 25 }), [table, JSON.stringify(scope)]);
  const { sel, toggle, clear } = useSelection<number>();
  const [draft, setDraft] = useState('{\n  "id": { "S": "1" }\n}');
  const rows = items.data?.Items ?? [];
  const cols = itemColumns(keySchema, rows);
  useEffect(clear, [items.data, clear]);
  const add = async () => {
    const parsed = parseObject(draft);
    if (!parsed.value) {
      notify(parsed.error ?? "That isn't JSON.", true);
      return;
    }
    const item = parsed.value;
    if (await attempt(() => call("dynamodb", "PutItem", { TableName: table, Item: item }))) {
      notify("Saved the item.");
      items.reload();
    }
  };
  const remove = async () => {
    for (const i of sel) await attempt(() => call("dynamodb", "DeleteItem", { TableName: table, Key: itemKey(keySchema, rows[i]) }));
    notify(sel.size === 1 ? "Deleted 1 item." : `Deleted ${sel.size} items.`);
    items.reload();
  };
  return (
    <>
      <Card>
        <CardHeader>
          <CardTitle>Items</CardTitle>
          <CardAction>
            <CardDescription>first 25 items</CardDescription>
            <Button variant="destructive" disabled={sel.size === 0} onClick={remove}>
              Delete
              <Trash2Icon data-icon="inline-end" />
            </Button>
            <Button onClick={items.reload} title="Refresh">
              <RefreshCwIcon />
            </Button>
          </CardAction>
        </CardHeader>
        <CardContent>
          {items.loading && !items.error && <Empty>Loading…</Empty>}
          {items.error && <Empty tone="error">{items.error}</Empty>}
          {rows.length > 0 && (
            <Table aria-label={`Items in ${table}`}>
              <colgroup>
                <col className="w-[31px]" />
                {cols.map((c) => <col key={c} />)}
              </colgroup>
              <TableHeader>
                <TableRow className="h-[34px]">
                  <TableHead />
                  {cols.map((c) => <TableHead key={c} className="truncate">{c}</TableHead>)}
                </TableRow>
              </TableHeader>
              <TableBody>
                {rows.map((r, i) => (
                  <TableRow key={i} data-state={sel.has(i) ? "selected" : undefined} className="cursor-pointer hover:bg-accent" onClick={() => toggle(i)}>
                    <TableCell>
                      <RowCheckbox checked={sel.has(i)} onToggle={() => toggle(i)} label={`Select item ${i + 1}`} />
                    </TableCell>
                    {cols.map((c) => <TableCell key={c} className="font-mono">{dynamoValue(r[c])}</TableCell>)}
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
          {items.data && rows.length === 0 && <Empty>No items in {table}.</Empty>}
        </CardContent>
      </Card>
      <Card>
        <CardHeader>
          <CardTitle>Add or replace an item</CardTitle>
        </CardHeader>
        <CardContent className="p-4">
          <FieldGroup>
            <Field>
              <FieldLabel>item</FieldLabel>
              <JsonField label="item" value={draft} onChange={setDraft} parseErrors />
            </Field>
            <p className="my-[1em] text-sm text-pretty text-muted-foreground">Write the attributes with their types, as DynamoDB JSON: {"{"}"id": {"{"}"S": "1"{"}"}{"}"}.</p>
            <Button variant="default" size="block" onClick={add}>
              Save item
              <PlusIcon data-icon="inline-end" />
            </Button>
          </FieldGroup>
        </CardContent>
      </Card>
    </>
  );
}

const samples: [SampleKind | "own", string][] = [["own", "Your event"], ["s3", "S3"], ["sqs", "SQS"], ["events", "EventBridge"]];

/** Invoke a function with an event, and show what it returned and logged. */
function InvokeFunction({ name }: { name: string }) {
  const { scope, run: call } = useAws();
  const { run, busy } = useRun();
  const [kind, setKind] = useState<SampleKind | "own">("own");
  const [event, setEvent] = useState("{}");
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
    const out = await run(() => call<Obj>("lambda", "Invoke", input));
    if (out) setResult(invokeResult(out));
  };
  return (
    <Card>
      <CardHeader>
        <CardTitle>Invoke</CardTitle>
        <CardAction>
          <Segmented label="Sample event" options={samples} value={kind} onChange={pick} />
        </CardAction>
      </CardHeader>
      <CardContent className="p-4">
        <FieldGroup>
          <Field>
            <FieldLabel>event</FieldLabel>
            <JsonField label="event" value={event} onChange={(v) => { setEvent(v); setKind("own"); }} parseErrors />
          </Field>
          <Button variant="default" size="block" disabled={busy} onClick={invoke}>
            Invoke
            <PlayIcon data-icon="inline-end" />
          </Button>
          {result && (
            <div className="flex min-w-0 flex-col gap-4">
              <Badge variant={result.error ? "destructive" : "ok"}>{result.error ? result.error : `status ${result.status}`}</Badge>
              <JsonViewer value={result.payload} label="Function result" className="max-h-[320px] rounded-lg border bg-background" />
              {result.logs.length > 0 && (
                <div aria-label="Function log">
                  {result.logs.map((l, i) => (
                    <LogLine key={i} time={i === 0 ? clock(new Date().toISOString()) : ""}>
                      {l}
                    </LogLine>
                  ))}
                </div>
              )}
            </div>
          )}
        </FieldGroup>
      </CardContent>
    </Card>
  );
}

/** Put one record on a delivery stream. */
function PutRecord({ stream }: { stream: string }) {
  const { run: call } = useAws();
  const { run, busy } = useRun();
  const [data, setData] = useState('{"hello":"world"}\n');
  const put = async () => {
    const out = await run(() => call<{ RecordId: string }>("firehose", "PutRecord", { DeliveryStreamName: stream, Record: { Data: encodeText(data) } }));
    if (out) notify(`Sent record ${out.RecordId}.`);
  };
  return (
    <Card>
      <CardHeader>
        <CardTitle>Send a record</CardTitle>
      </CardHeader>
      <CardContent className="p-4">
        <FieldGroup>
          <Field>
            <FieldLabel htmlFor="record-data">data</FieldLabel>
            <Textarea id="record-data" value={data} onChange={(e) => setData(e.target.value)} />
          </Field>
          <Button variant="default" size="block" disabled={busy} onClick={put}>
            Send record
            <SendIcon data-icon="inline-end" />
          </Button>
        </FieldGroup>
      </CardContent>
    </Card>
  );
}

/** Put one record on a Kinesis stream. */
function PutStreamRecord({ stream }: { stream: string }) {
  const { run: call } = useAws();
  const { run, busy } = useRun();
  const [key, setKey] = useState("");
  const [data, setData] = useState('{"hello":"world"}');
  const put = async () => {
    const out = await run(() => call<{ ShardId: string }>("kinesis", "PutRecord", putRecordInput(stream, key, data)));
    if (out) notify(`Sent record to ${out.ShardId}.`);
  };
  return (
    <Card>
      <CardHeader>
        <CardTitle>Send a record</CardTitle>
      </CardHeader>
      <CardContent className="p-4">
        <FieldGroup>
          <Field>
            <FieldLabel htmlFor="partition-key">partition key</FieldLabel>
            <Input id="partition-key" className="font-mono" value={key} placeholder="orders-42" onChange={(e) => setKey(e.target.value)} />
          </Field>
          <Field>
            <FieldLabel htmlFor="record-data">data</FieldLabel>
            <Textarea id="record-data" value={data} onChange={(e) => setData(e.target.value)} />
          </Field>
          <Button variant="default" size="block" disabled={busy || key === ""} onClick={put}>
            Send record
            <SendIcon data-icon="inline-end" />
          </Button>
        </FieldGroup>
      </CardContent>
    </Card>
  );
}

/** Read the records a stream holds, shard by shard (the first ten), from the
 *  oldest one kept. */
function StreamRecords({ stream }: { stream: string }) {
  const { run: call } = useAws();
  const [rows, setRows] = useState<StreamRecord[] | null>(null);
  const read = async () => {
    const all = await attempt(async () => {
      const shards = await call<{ Shards?: { ShardId: string }[] }>("kinesis", "ListShards", { StreamName: stream });
      const found: StreamRecord[] = [];
      for (const { ShardId } of (shards.Shards ?? []).slice(0, 10)) {
        const it = await call<{ ShardIterator: string }>("kinesis", "GetShardIterator", shardIteratorInput(stream, ShardId));
        const out = await call<Obj>("kinesis", "GetRecords", { ShardIterator: it.ShardIterator, Limit: 25 });
        found.push(...streamRecords(ShardId, out));
      }
      return found;
    });
    if (all) setRows(all);
  };
  return (
    <Card>
      <CardHeader>
        <CardTitle>Records</CardTitle>
        <CardAction>
          <Button onClick={read}>
            Read
            <DownloadIcon data-icon="inline-end" />
          </Button>
        </CardAction>
      </CardHeader>
      <CardContent>
        {rows === null && <Empty>Read to see the records in this stream.</Empty>}
        {rows?.length === 0 && <Empty>This stream has no records.</Empty>}
        {rows?.map((r) => (
          <MessageCard
            key={r.shard + r.sequence}
            meta={
              <>
                <span>{r.key}</span>
                <span className="flex-1" />
                <span>{r.shard}</span>
              </>
            }
          >
            {r.data}
          </MessageCard>
        ))}
      </CardContent>
    </Card>
  );
}
