// What Terraform manages (GET api/v1/terraform), matched to the resources
// the console shows, and what the next apply would undo.

import type { Obj } from "./edit";
import { apiRoot } from "./catalog";
import { listKey, object as isObj, project, snake, type ProjectionContext, type SchemaBlock } from "./terraformFields";
import { diffLists } from "./terraformLists";

export { snake };

export interface TFResource {
  address: string;
  dir: string;
  type: string;
  schema?: SchemaBlock;
  sensitive_paths?: string[][];
  attributes: Record<string, unknown>; // as the state has them: nested blocks are lists of objects
}

/** Terraform resource types by the gcp-local service that serves them. */
const prefixes: [string, string][] = [
  ["google_storage_", "storage"],
  ["google_pubsub_", "pubsub"],
  ["google_cloudfunctions2_", "functions"],
  ["google_cloudfunctions_", "functions"],
  ["google_service_account", "iam"],
  ["google_project_iam_custom_role", "iam"],
  ["google_secret_manager_", "secretmanager"],
  ["google_cloud_run_", "run"],
  ["google_firestore_", "firestore"],
  ["google_compute_", "compute"],
  ["google_cloud_tasks_", "tasks"],
  ["google_cloud_scheduler_", "scheduler"],
  ["google_kms_", "kms"],
  ["google_artifact_registry_", "artifactregistry"],
  ["google_eventarc_", "eventarc"],
  ["google_logging_", "logging"],
  ["google_monitoring_", "monitoring"],
  ["google_dns_", "dns"],
  ["google_redis_", "redis"],
  ["google_sql_", "sql"],
  ["google_spanner_", "spanner"],
  ["google_bigtable_", "bigtable"],
  ["google_datastore_", "datastore"],
  ["google_bigquery_", "bigquery"],
  ["google_workflows_", "workflows"],
  ["google_alloydb_", "alloydb"],
  ["google_billing_", "billing"],
];

/** Terraform resource types by the aws-local console type that shows them:
 *  [Terraform type, service, type key]. Only these are matched; the provider
 *  has hundreds more, which aws-local doesn't serve or the console doesn't list. */
const awsTypes: [string, string, string][] = [
  ["aws_security_group", "ec2", "securityGroups"],
  ["aws_s3_bucket", "s3", "buckets"],
  ["aws_sqs_queue", "sqs", "queues"],
  ["aws_sns_topic", "sns", "topics"],
  ["aws_sns_topic_subscription", "sns", "subscriptions"],
  ["aws_secretsmanager_secret", "secretsmanager", "secrets"],
  ["aws_ssm_parameter", "ssm", "parameters"],
  ["aws_kms_key", "kms", "keys"],
  ["aws_kms_alias", "kms", "aliases"],
  ["aws_dynamodb_table", "dynamodb", "tables"],
  ["aws_iam_role", "iam", "roles"],
  ["aws_iam_user", "iam", "users"],
  ["aws_iam_policy", "iam", "policies"],
  ["aws_cloudwatch_log_group", "logs", "groups"],
  ["aws_cloudwatch_log_stream", "logs", "streams"],
  ["aws_cloudwatch_event_bus", "events", "buses"],
  ["aws_cloudwatch_event_rule", "events", "rules"],
  ["aws_kinesis_firehose_delivery_stream", "firehose", "streams"],
  ["aws_kinesis_stream", "kinesis", "streams"],
  ["aws_lambda_function", "lambda", "functions"],
];

/** The console service and type an AWS Terraform resource type is shown as. */
export function awsTypeOf(tfType: string): { service: string; type: string } | undefined {
  const t = awsTypes.find(([name]) => name === tfType);
  return t && { service: t[1], type: t[2] };
}

export function serviceOf(tfType: string): string {
  return prefixes.find(([p]) => tfType.startsWith(p))?.[1] ?? awsTypeOf(tfType)?.service ?? "";
}

/** The Terraform resource that manages an AWS resource, if any: of the type
 *  the console shows it as, with its id, ARN or name the resource's own. id is
 *  what the console names it by (a queue's URL, a role's name); item is the
 *  resource as the service returns it. */
export function managedByAws(rs: TFResource[], service: string, typeKey: string, id: string, item: Obj): TFResource | undefined {
  const arns = [item.Arn, item.ARN, item.QueueArn, item.TopicArn, item.SubscriptionArn, item.FunctionArn, item.KeyArn, item.DeliveryStreamARN, item.StreamARN].filter((v): v is string => typeof v === "string");
  const attrs = typeof item.Attributes === "object" && item.Attributes !== null ? (item.Attributes as Obj) : {};
  for (const k of ["QueueArn", "TopicArn", "SubscriptionArn"]) if (typeof attrs[k] === "string") arns.push(attrs[k] as string);
  const mine = new Set([id, id.split("/").pop() ?? id, ...arns]);
  return rs.find((r) => {
    const t = awsTypeOf(r.type);
    if (!t || t.service !== service || t.type !== typeKey) return false;
    const a = r.attributes;
    return ["id", "arn", "name", "url", "function_name"].some((k) => typeof a[k] === "string" && mine.has(a[k] as string));
  });
}

/** How many Terraform resources manage each AWS service's resources: the
 *  ones of a type the console lists, by service. */
export function managedByService(rs: TFResource[]): Record<string, number> {
  const out: Record<string, number> = {};
  for (const r of rs) {
    const t = awsTypeOf(r.type);
    if (t) out[t.service] = (out[t.service] ?? 0) + 1;
  }
  return out;
}

/** An AWS resource with its Attributes map spread out beside its other
 *  fields, which is how Terraform has a queue's or a topic's settings: as
 *  attributes of the resource. Everything else is as it is. */
export function flattenAttributes(doc: Obj): Obj {
  if (typeof doc.Attributes !== "object" || doc.Attributes === null || Array.isArray(doc.Attributes)) return doc;
  const { Attributes, ...rest } = doc;
  return { ...rest, ...(Attributes as Obj) };
}

const pathOf = (u: string) => u.replace(/^[a-z]+:\/\/[^/]+/, "");
const relOf = (p: string) => p.slice(apiRoot(p).length);

/** The Terraform resource that manages a resource, if any. getPath is the
 *  resource's own URL path ("/v1/projects/p/topics/t"); typeName is its
 *  catalog type's name ("topics"), to tell apart short ids that repeat
 *  across types (an instance and a database both named "orders"). */
export function managedBy(rs: TFResource[], service: string, typeName: string, getPath: string, item: Obj): TFResource | undefined {
  const rel = relOf(getPath); // "projects/p/topics/t", "b/my-bucket"
  const self = typeof item.selfLink === "string" ? relOf(pathOf(item.selfLink)) : "";
  const singular = typeName.toLowerCase().replace(/ies$/, "y").replace(/s$/, "");
  return rs.find((r) => {
    if (serviceOf(r.type) !== service) return false;
    const id = String(r.attributes.id ?? "");
    const tfSelf = typeof r.attributes.self_link === "string" ? relOf(pathOf(r.attributes.self_link)) : "";
    if (id.includes("/") && (id === rel || id === item.name)) return true;
    if (tfSelf && (tfSelf === rel || tfSelf === self)) return true;
    // A short id ("my-bucket"): the same last segment, on a resource type
    // whose name ends like the catalog type's.
    if (id && !id.includes("/") && rel.endsWith("/" + id)) {
      return r.type.replace(/_/g, "").endsWith(singular.toLowerCase());
    }
    return false;
  });
}

export interface Drift {
  field: string; // the API's name
  attribute: string; // Terraform's
  from: unknown; // what Terraform's state has
  to: unknown; // what the edit sets the field to
  keep: unknown; // the state's value with the edit applied, as Terraform has it
}

/** Deep equality, whatever the order of an object's keys. */
export function same(a: unknown, b: unknown): boolean {
  if (Array.isArray(a) || Array.isArray(b)) return Array.isArray(a) && Array.isArray(b) && a.length === b.length && a.every((x, i) => same(x, b[i]));
  if (isObj(a) && isObj(b)) {
    const keys = new Set([...Object.keys(a), ...Object.keys(b)]);
    return [...keys].every((k) => same(a[k], b[k]));
  }
  return a === b;
}

/** The two forms of a Google resource reference. Keep the full resource path
 *  when both sides supply one, so a change of project or region is visible. */
function reference(value: string): string | undefined {
  const relative = value.replace(/^https?:\/\/[^/]+\.googleapis\.com\/(?:[^/]+\/)*?(?=projects\/)/, "");
  return /^projects\/[^/]+\/.+\/[^/]+$/.test(relative) ? relative : undefined;
}

function equivalent(a: unknown, b: unknown): boolean {
  if (same(a, b)) return true;
  if (typeof a === "string" && typeof b === "string") {
    const left = reference(a);
    const right = reference(b);
    if (left && right) return left === right;
    if (left && !b.includes("/")) return left.endsWith("/" + b);
    if (right && !a.includes("/")) return right.endsWith("/" + a);
    if (/^[{[]/.test(a.trim()) && /^[{[]/.test(b.trim())) {
      try {
        return same(JSON.parse(a), JSON.parse(b));
      } catch {
        return false;
      }
    }
  }
  const seconds = (v: unknown) => typeof v === "string" && /^-?\d+(?:\.\d+)?s$/.test(v) ? Number(v.slice(0, -1)) : v;
  return seconds(a) === seconds(b);
}

function reconcile(state: unknown, before: unknown, after: unknown, path: string, c: ProjectionContext): unknown {
  if (equivalent(before, after) || equivalent(state, after)) return state;
  if (after === undefined) return c.live ? state : undefined;
  if (isObj(after) && (isObj(before) || isObj(state))) {
    const old = isObj(before) ? before : {};
    const saved = isObj(state) ? state : {};
    const out = { ...saved };
    for (const name of new Set([...Object.keys(old), ...Object.keys(after)])) {
      const value = c.maps.has(path) && !Object.hasOwn(after, name)
        ? undefined
        : reconcile(saved[name], old[name], after[name], path + "." + name, c);
      if (value === undefined) delete out[name];
      else out[name] = value;
    }
    return out;
  }
  if (Array.isArray(after) && Array.isArray(state)) {
    const old = Array.isArray(before) ? before : [];
    const field = path.slice(path.lastIndexOf(".") + 1);
    const key = listKey(c.type, field) ?? (c.sets.has(path) ? (value: unknown) => {
      // Scalar Terraform sets have identity by value. Object sets need a
      // provider-specific key because their fields can also change.
      return isObj(value) || Array.isArray(value) ? undefined : JSON.stringify(value);
    } : undefined);
    const edits = diffLists(old, after, equivalent, key);
    const byState = new Map(diffLists(state, old, equivalent, key).matched.map((pair) => [pair.before, pair.after]));
    const removed = new Set(edits.removed);
    const changed = new Map(edits.changed.map((pair) => [pair.before, pair.after]));
    const matchedOld = new Set(byState.values());
    const keep = state.flatMap((value, index) => {
      const previous = byState.get(index);
      if (previous === undefined) return [value];
      if (removed.has(previous)) return [];
      const next = changed.get(previous);
      return [next === undefined ? value : reconcile(value, old[previous], after[next], path, c)];
    });
    for (const { before: previous, after: next } of edits.changed) {
      if (!matchedOld.has(previous)) keep.push(after[next]);
    }
    return keep.concat(edits.added.map((index) => after[index]));
  }
  return after;
}

/** Drift from state for either an API document or a proposed console edit.
 *  A live read can only compare the fields the API exposes. */
/** Null, an empty list and an empty map: the API omits what Terraform stores
 *  as empty, and the reverse, so they aren't drift. */
const empty = (v: unknown) => v === null || v === undefined || (Array.isArray(v) && v.length === 0) || (isObj(v) && Object.keys(v).length === 0);

function compare(r: TFResource, after: Obj, before?: Obj): Drift[] {
  const c: ProjectionContext = {
    type: r.type, live: before === undefined, sets: new Set(), maps: new Set(),
    sensitive: new Set(r.sensitive_paths?.map((path) => [r.type, ...path].join("."))),
  };
  const next = project(c, after, r.attributes, r.schema);
  const old = before ? project(c, before, r.attributes, r.schema) : undefined;
  const out: Drift[] = [];
  for (const attribute of new Set([...Object.keys(old?.values ?? {}), ...Object.keys(next.values)])) {
    const from = r.attributes[attribute];
    const value = next.values[attribute];
    if (!old && (value === null || value === undefined || (from === undefined && same(value, [])))) continue;
    const field = next.fields[attribute] ?? old?.fields[attribute] ?? attribute;
    const keep = reconcile(from, old ? old.values[attribute] : from, value, r.type + "." + attribute, c);
    if (!same(from, keep) && !(empty(from) && empty(keep))) out.push({ field, attribute, from, to: after[field], keep });
  }
  return out;
}

export function liveDrift(r: TFResource, api: Obj): Drift[] {
  return compare(r, api);
}

export function drift(r: TFResource, changed: string[], after: Obj, before: Obj): { drift: Drift[] } {
  const fields = new Set(changed);
  const pick = (doc: Obj) => Object.fromEntries(Object.entries(doc).filter(([name]) => fields.has(name)));
  return { drift: compare(r, pick(after), pick(before)) };
}

/** One HCL value, as a configuration would write it. */
export function hclValue(v: unknown): string {
  if (typeof v === "string") return JSON.stringify(v);
  if (typeof v === "number" || typeof v === "boolean") return String(v);
  if (v === undefined || v === null) return "null";
  return JSON.stringify(v);
}

const hclKey = (k: string) => (/^[A-Za-z_][A-Za-z0-9_-]*$/.test(k) ? k : JSON.stringify(k));
const blank = (v: unknown) => v === null || v === undefined || v === "" || (Array.isArray(v) && v.length === 0) || (isObj(v) && Object.keys(v).length === 0);

/** An attribute as HCL lines: a list of objects is nested blocks, an object
 *  a map. A block leaves out what is blank (the state has every attribute,
 *  set or not). */
function hclLines(name: string, v: unknown, depth: number, width = 0): string[] {
  const ind = "  ".repeat(depth);
  if (Array.isArray(v) && v.length > 0 && v.every(isObj)) {
    return v.flatMap((o) => [`${ind}${name} {`, ...Object.entries(o).filter(([, x]) => !blank(x)).flatMap(([k, x]) => hclLines(k, x, depth + 1)), `${ind}}`]);
  }
  if (isObj(v) && Object.keys(v).length > 0) {
    return [`${ind}${name} = {`, ...Object.entries(v).map(([k, x]) => `${ind}  ${hclKey(k)} = ${hclValue(x)}`), `${ind}}`];
  }
  return [`${ind}${name.padEnd(width)} = ${hclValue(v)}`];
}

export interface DiffLine {
  sign: " " | "-" | "+";
  text: string;
}

/** The lines two lists share are context; the others are removed and added. */
function lineDiff(a: string[], b: string[]): DiffLine[] {
  const lcs = Array.from({ length: a.length + 1 }, () => new Array<number>(b.length + 1).fill(0));
  for (let i = a.length - 1; i >= 0; i--) {
    for (let j = b.length - 1; j >= 0; j--) lcs[i][j] = a[i] === b[j] ? lcs[i + 1][j + 1] + 1 : Math.max(lcs[i + 1][j], lcs[i][j + 1]);
  }
  const out: DiffLine[] = [];
  let i = 0;
  let j = 0;
  const removed: string[] = [];
  const added: string[] = [];
  const flush = () => {
    out.push(...removed.splice(0).map((text) => ({ sign: "-" as const, text })), ...added.splice(0).map((text) => ({ sign: "+" as const, text })));
  };
  while (i < a.length || j < b.length) {
    if (i < a.length && j < b.length && a[i] === b[j]) {
      flush();
      out.push({ sign: " ", text: a[i] });
      i++;
      j++;
    } else if (j >= b.length || (i < a.length && lcs[i + 1][j] >= lcs[i][j + 1])) removed.push(a[i++]);
    else added.push(b[j++]);
  }
  flush();
  return out;
}

/** Keeps the changed lines and `context` lines around them; a longer
 *  unchanged run becomes one "…" line. */
export function trimContext(lines: DiffLine[], context = 2): DiffLine[] {
  const near = lines.map((l, i) => l.sign !== " " || lines.slice(Math.max(0, i - context), i + context + 1).some((x) => x.sign !== " "));
  const out: DiffLine[] = [];
  lines.forEach((l, i) => {
    if (near[i]) out.push(l);
    else if (out[out.length - 1]?.text !== "  …") out.push({ sign: " ", text: "  …" });
  });
  return out;
}

/** What changes in the configuration, as a diff of HCL (scalar attributes
 *  aligned on "="), and the HCL that keeps the edit, to copy. */
export function hclDiff(ds: Drift[]): { lines: DiffLine[]; keep: string[] } {
  const width = Math.max(0, ...ds.map((d) => d.attribute.length));
  const lines: DiffLine[] = [];
  const keep: string[] = [];
  for (const d of ds) {
    const to = hclLines(d.attribute, d.keep, 1, width);
    lines.push(...trimContext(lineDiff(hclLines(d.attribute, d.from, 1, width), to)));
    keep.push(...to);
  }
  return { lines, keep };
}
