// The inputs and outputs of the actions an AWS resource has beside its
// fields: invoking a function, uploading an object, reading a DynamoDB item.
// The calls themselves go through awsCall; these are the rules around them.

import type { Obj } from "./edit";
import { decodeText, encodeText } from "./text";

export type SampleKind = "s3" | "sqs" | "events";

/** An event a function can be tried with, in the shape its trigger sends:
 *  pretty-printed JSON. */
export function sampleEvent(kind: SampleKind, account: string, region: string, now: Date): string {
  const time = now.toISOString();
  const events: Record<SampleKind, Obj> = {
    s3: {
      Records: [
        {
          eventVersion: "2.1", eventSource: "aws:s3", awsRegion: region, eventTime: time, eventName: "ObjectCreated:Put",
          s3: { bucket: { name: "example-bucket", arn: "arn:aws:s3:::example-bucket" }, object: { key: "hello.txt", size: 5 } },
        },
      ],
    },
    sqs: {
      Records: [
        {
          messageId: "00000000-0000-0000-0000-000000000000", receiptHandle: "example-receipt-handle", body: "hello", attributes: {}, messageAttributes: {},
          eventSource: "aws:sqs", eventSourceARN: `arn:aws:sqs:${region}:${account}:example-queue`, awsRegion: region,
        },
      ],
    },
    events: {
      version: "0", id: "00000000-0000-0000-0000-000000000000", "detail-type": "Example", source: "example.app", account, time, region, resources: [], detail: { hello: "world" },
    },
  };
  return JSON.stringify(events[kind], null, 2);
}

/** What Invoke takes through the console: the event as the JSON it is (the
 *  call table doesn't want it as base64), and the last of the function's log
 *  as the answer's LogResult. */
export function invokeInput(functionName: string, event: string): Obj {
  let payload: unknown;
  try {
    payload = JSON.parse(event);
  } catch {
    throw new Error("The event has to be JSON.");
  }
  return { FunctionName: functionName, Payload: payload, LogType: "Tail" };
}

export interface Invoked {
  status: number;
  error: string; // the function's own error type, if it failed
  payload: string;
  logs: string[];
}

/** An Invoke answer as text: the payload (JSON, as the function returned it)
 *  and the log lines the function wrote (LogResult is base64). */
export function invokeResult(out: Obj): Invoked {
  const log = typeof out.LogResult === "string" && out.LogResult !== "" ? decodeText(out.LogResult) ?? "" : "";
  return {
    status: typeof out.StatusCode === "number" ? out.StatusCode : 0,
    error: typeof out.FunctionError === "string" ? out.FunctionError : "",
    payload: out.Payload === undefined ? "" : JSON.stringify(out.Payload, null, 2),
    logs: log.split("\n").filter((l) => l !== ""),
  };
}

/** A file's bytes as base64, for a blob member. */
export function toBase64(bytes: Uint8Array): string {
  let s = "";
  for (let i = 0; i < bytes.length; i += 0x8000) s += String.fromCharCode(...bytes.subarray(i, i + 0x8000));
  return btoa(s);
}

export function fromBase64(b64: string): Uint8Array {
  const s = atob(b64);
  return Uint8Array.from(s, (c) => c.charCodeAt(0));
}

/** JSON the user typed, or why it isn't. */
export function parseObject(text: string): { value?: Obj; error?: string } {
  try {
    const v = JSON.parse(text);
    if (typeof v === "object" && v !== null && !Array.isArray(v)) return { value: v as Obj };
    return { error: "This has to be a JSON object." };
  } catch (e) {
    return { error: (e as Error).message };
  }
}

/** A DynamoDB attribute value as text for a table cell: {"S":"a"} is a,
 *  {"N":"3"} is 3, and anything else its JSON. */
export function dynamoValue(v: unknown): string {
  if (typeof v !== "object" || v === null) return String(v ?? "");
  const [[type, value] = ["", ""]] = Object.entries(v);
  if (type === "S" || type === "N") return String(value);
  if (type === "BOOL") return String(value);
  if (type === "NULL") return "null";
  return JSON.stringify(v);
}

/** The key of a DynamoDB item, from the table's key schema: the key
 *  attributes of the item, as DynamoDB takes them. */
export function itemKey(keySchema: { AttributeName: string }[] | undefined, item: Obj): Obj {
  return Object.fromEntries((keySchema ?? []).map((k) => [k.AttributeName, item[k.AttributeName]]));
}

/** The attributes an items table shows: the key first, then the rest in the
 *  order they appear, up to max. */
export function itemColumns(keySchema: { AttributeName: string }[] | undefined, items: Obj[], max = 5): string[] {
  const out = (keySchema ?? []).map((k) => k.AttributeName);
  for (const it of items) {
    for (const k of Object.keys(it)) if (!out.includes(k)) out.push(k);
  }
  return out.slice(0, max);
}

/** The call that puts one record on a Kinesis stream. */
export function putRecordInput(stream: string, partitionKey: string, data: string): Obj {
  return { StreamName: stream, PartitionKey: partitionKey, Data: encodeText(data) };
}

/** The call that opens a reader on one shard at the oldest record kept. (A
 *  LATEST reader opened and read at once never sees anything, so the console
 *  doesn't offer one.) */
export function shardIteratorInput(stream: string, shardId: string): Obj {
  return { StreamName: stream, ShardId: shardId, ShardIteratorType: "TRIM_HORIZON" };
}

export interface StreamRecord {
  shard: string;
  sequence: string;
  key: string;
  data: string;
}

/** The records in a GetRecords answer, newest first, with their data as text. */
export function streamRecords(shard: string, out: Obj | undefined): StreamRecord[] {
  const raw = (out?.Records as Obj[] | undefined) ?? [];
  return raw
    .map((r) => ({ shard, sequence: String(r.SequenceNumber ?? ""), key: String(r.PartitionKey ?? ""), data: typeof r.Data === "string" ? decodeText(r.Data) ?? "(binary)" : "" }))
    .reverse();
}
