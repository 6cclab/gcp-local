// Working with an AWS resource type through its operations: the calls that
// list, read, change, create and delete one, built from the catalog's
// {op} methods and the Smithy shapes behind them. A call is an operation name
// and a JSON input; api.ts sends it (awsCall).

import { changedFields, type Obj } from "./edit";
import { type Catalog, type OpMethod, type Params, type Schema, type Type, isOp, resolve } from "./catalog";

export interface Call {
  op: string;
  body: Obj;
}

function method(t: Type, kind: string): OpMethod | undefined {
  const m = t.methods[kind];
  return isOp(m) ? m : undefined;
}

const isPlain = (v: unknown): v is Obj => typeof v === "object" && v !== null && !Array.isArray(v);

/** The call that lists one page: the type's defaults, then the parent's ids
 *  (a bucket's name for its objects), then the page token. */
export function listCall(t: Type, params: Params, token = ""): Call {
  const m = method(t, "list")!;
  const body: Obj = { ...m.defaults, ...params };
  if (token && m.tokenIn) body[m.tokenIn] = token;
  return { op: m.op, body };
}

/** The items of a list response, and the token for the next page ("" at the
 *  end). Some lists hold only ids (queue URLs, table names): each becomes an
 *  object named by the type's id, so every item is one. */
export function listed(t: Type, out: Obj | undefined): { items: Obj[]; next: string } {
  const key = t.itemId ?? t.id!;
  const raw = (out?.[t.items] as unknown[] | undefined) ?? [];
  const items = raw.map((x) => (isPlain(x) ? x : { [key]: x }));
  const tokenOut = method(t, "list")?.tokenOut;
  const next = tokenOut ? out?.[tokenOut] : undefined;
  return { items, next: typeof next === "string" ? next : "" };
}

/** The call that reads one resource, or undefined for a type that has none
 *  (its list item is all there is). */
export function getCall(t: Type, params: Params): Call | undefined {
  const m = method(t, "get");
  return m && { op: m.op, body: { ...m.defaults, ...params } };
}

/** The resource in a get response: the member that wraps it (a role's
 *  "Role"), without the response metadata. */
export function resourceOf(t: Type, out: Obj): Obj {
  const inner = t.unwrap ? out[t.unwrap] : out;
  const { ResponseMetadata: _, ...rest } = (isPlain(inner) ? inner : {}) as Obj; // eslint-disable-line @typescript-eslint/no-unused-vars
  return rest;
}

export function deleteCall(t: Type, params: Params): Call {
  const m = method(t, "delete")!;
  return { op: m.op, body: { ...m.defaults, ...params } };
}

/** A resource's name from its id: a queue's URL is its last segment, an
 *  ARN's its resource name; anything else is as it is. */
export function shortId(id: string): string {
  if (/^https?:\/\//.test(id)) return id.split("/").pop() || id;
  if (id.startsWith("arn:")) return id.split(/[:/]/).pop() || id;
  return id;
}

/** A list item's display name: its id, short. */
export function itemName(t: Type, item: Obj): string {
  return shortId(String(item[t.itemId ?? t.id!] ?? ""));
}

/** A field's value as the console shows it. A timestamp is a UTC date and
 *  time (the call endpoint sends epoch seconds); an IAM policy document,
 *  which IAM returns URL-encoded, is decoded. Anything else is as it is. */
export function shown(s: Schema | undefined, v: unknown): unknown {
  if (s?.format === "timestamp" && typeof v === "number" && Number.isFinite(v)) return new Date(v * 1000).toISOString();
  if (typeof v === "string" && /^%7B/i.test(v)) {
    try {
      const doc = decodeURIComponent(v);
      JSON.parse(doc);
      return doc;
    } catch {
      return v;
    }
  }
  return v;
}

/** The member of the update's input that the changed field is set through:
 *  the field itself, or a structure member that holds it (S3's
 *  VersioningConfiguration holds Status). Not one the resource has a field
 *  of its own for: a bus's Arn isn't its DeadLetterConfig's Arn. */
function holderOf(cat: Catalog, service: string, t: Type, props: Record<string, Schema>, field: string): string | undefined {
  if (field in props) return field;
  const own = cat.schemas[service]?.[t.schema]?.properties ?? {};
  return Object.entries(props).find(([k, p]) => !(k in own) && field in (resolve(cat, service, p)?.properties ?? {}))?.[0];
}

function updateInput(cat: Catalog, service: string, t: Type): { m: OpMethod; props: Record<string, Schema> } | undefined {
  const m = method(t, "update");
  return m && { m, props: cat.schemas[service]?.[m.body ?? ""]?.properties ?? {} };
}

/** Whether an edit to a field can be saved: the update takes it, and it
 *  isn't the id the update finds the resource by (a role's RoleName). */
export function canChange(cat: Catalog, service: string, t: Type, field: string): boolean {
  const u = updateInput(cat, service, t);
  if (!u || field === (t.itemId ?? t.id)) return false;
  return holderOf(cat, service, t, u.props, field) !== undefined || (!!t.kv && field === "Attributes");
}

const isMap = (s: Schema | undefined) => !!s && !!s.additionalProperties && !s.properties;

/** The calls that save an edit (before → after). Only what changed is sent,
 *  with the resource's ids; an operation named Put* replaces the resource, so
 *  it also gets every field the resource has that the operation takes. A map
 *  (a queue's Attributes) sends only the entries that changed; an
 *  attribute-per-call update (SNS) makes one call for each. A field the
 *  update doesn't take is an error, not a silent drop. */
export function saveCalls(cat: Catalog, service: string, t: Type, before: Obj, after: Obj, params: Params): Call[] {
  const changed = changedFields(before, after);
  if (changed.length === 0) return [];
  const u = updateInput(cat, service, t);
  if (!u) throw new Error("This can't be changed here.");
  const { m, props } = u;
  const ids: Obj = {};
  for (const k of Object.keys(params)) if (k in props || k === t.id) ids[k] = params[k];

  if (t.kv) {
    const was = isPlain(before.Attributes) ? before.Attributes : {};
    const now = isPlain(after.Attributes) ? after.Attributes : {};
    const other = changed.filter((f) => f !== "Attributes");
    if (other.length) throw new Error(`${other[0]} can't be changed here. ${m.op} sets one attribute at a time.`);
    return Object.keys(now)
      .filter((k) => JSON.stringify(was[k]) !== JSON.stringify(now[k]))
      .map((k) => ({ op: m.op, body: { ...m.defaults, ...ids, AttributeName: k, AttributeValue: typeof now[k] === "string" ? now[k] : JSON.stringify(now[k]) } }));
  }

  const body: Obj = { ...m.defaults, ...ids };
  if (m.op.startsWith("Put")) {
    for (const [k, v] of Object.entries(before)) if (k in props && !(k in body)) body[k] = v;
  }
  for (const f of changed) {
    const now = after[f];
    if (now === undefined) continue; // an input can't say "unset"
    const holder = holderOf(cat, service, t, props, f);
    if (!holder) throw new Error(`${f} can't be changed here. ${m.op} doesn't take it.`);
    if (holder === f) {
      const was = before[f];
      body[f] = isMap(resolve(cat, service, props[f])) && isPlain(was) && isPlain(now) ? Object.fromEntries(Object.entries(now).filter(([k, v]) => JSON.stringify(was[k]) !== JSON.stringify(v))) : now;
    } else {
      body[holder] = { ...(isPlain(body[holder]) ? (body[holder] as Obj) : {}), [f]: now };
    }
  }
  return [{ op: m.op, body }];
}

/** A new resource's starting JSON: the create input's required members, each
 *  with an empty value of its kind, for the editor to fill in. */
export function createStart(cat: Catalog, service: string, t: Type): Obj {
  const m = method(t, "create");
  const schema = cat.schemas[service]?.[m?.body ?? ""];
  const out: Obj = {};
  for (const name of schema?.required ?? []) out[name] = emptyOf(resolve(cat, service, schema?.properties?.[name]));
  return out;
}

function emptyOf(s: Schema | undefined): unknown {
  switch (s?.type) {
    case "integer":
    case "number":
      return 0;
    case "boolean":
      return false;
    case "array":
      return [];
    case "object":
      return {};
    default:
      return "";
  }
}

/** Where deleting isn't deleting: KMS only schedules a key's deletion, so the
 *  key is disabled now and goes after its waiting period. */
export function scheduledDeletion(t: Type): { days: number } | undefined {
  const m = method(t, "delete");
  return m?.op === "ScheduleKeyDeletion" ? { days: Number(m.defaults?.PendingWindowInDays ?? 30) } : undefined;
}

export function createCall(t: Type, body: Obj): Call {
  const m = method(t, "create")!;
  return { op: m.op, body: { ...m.defaults, ...body } };
}

/** A line about a resource under its id: its state, runtime or type. */
export function describe(item: Obj): string {
  const attrs = isPlain(item.Attributes) ? item.Attributes : {};
  const both = { ...attrs, ...item };
  const keys = ["State", "Status", "TableStatus", "DeliveryStreamStatus", "KeyState", "Runtime", "Type", "BillingMode", "Protocol", "Endpoint"];
  const parts = keys.filter((k) => typeof both[k] === "string" && both[k] !== "").map((k) => String(both[k]));
  const arn = [both.Arn, both.QueueArn, both.TopicArn, both.SubscriptionArn, both.FunctionArn, both.ARN].find((v) => typeof v === "string" && v.startsWith("arn:"));
  return [...parts.slice(0, 3), ...(parts.length === 0 && typeof arn === "string" ? [arn] : [])].join(" · ");
}
