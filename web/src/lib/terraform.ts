// What Terraform manages (GET /_gcp-local/api/v1/terraform), matched to
// the resources the console shows, and what the next apply would undo.

import type { Obj } from "./edit";
import { apiRoot } from "./catalog";

export interface TFResource {
  address: string;
  dir: string;
  type: string;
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
];

export function serviceOf(tfType: string): string {
  return prefixes.find(([p]) => tfType.startsWith(p))?.[1] ?? "";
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

/** "ackDeadlineSeconds" → "ack_deadline_seconds". */
export function snake(s: string): string {
  return s.replace(/([a-z0-9])([A-Z])/g, "$1_$2").toLowerCase();
}

export interface Drift {
  field: string; // the API's name
  attribute: string; // Terraform's
  from: unknown; // what Terraform's state has
  to: unknown; // what the edit sets the field to
  keep: unknown; // the state's value with the edit applied, as Terraform has it
}

const isObj = (v: unknown): v is Record<string, unknown> => typeof v === "object" && v !== null && !Array.isArray(v);

/** Deep equality, whatever the order of an object's keys. */
export function same(a: unknown, b: unknown): boolean {
  if (Array.isArray(a) || Array.isArray(b)) return Array.isArray(a) && Array.isArray(b) && a.length === b.length && a.every((x, i) => same(x, b[i]));
  if (isObj(a) && isObj(b)) {
    const keys = new Set([...Object.keys(a), ...Object.keys(b)]);
    return [...keys].every((k) => same(a[k], b[k]));
  }
  return a === b;
}

/** API fields Terraform names or nests differently, by Terraform type:
 *  the attribute, and where in the API's value the attribute's value is. */
const aliases: Record<string, Record<string, { attribute: string; path: string[] }>> = {
  google_storage_bucket: { lifecycle: { attribute: "lifecycle_rule", path: ["rule"] } },
};

const pick = (v: unknown, path: string[]) => path.reduce<unknown>((x, k) => (isObj(x) ? x[k] : undefined), v);

/** An API value as Terraform's state has it, following the shape of g (the
 *  state's value at that place, if it has one). Terraform keeps a nested
 *  block as a list of objects with snake_case names; a map keeps its keys as
 *  they are. `block` says v is the body of a block. */
function toState(v: unknown, g: unknown, block = false): unknown {
  if (Array.isArray(v)) return v.map((e, i) => toState(e, Array.isArray(g) ? g[i] : undefined, true));
  if (isObj(v)) {
    const body = (guide: Record<string, unknown> | undefined, snakeKeys: boolean) =>
      Object.fromEntries(
        Object.entries(v)
          .filter(([, x]) => x !== undefined)
          .map(([k, x]) => {
            const key = guide && k in guide ? k : snakeKeys ? snake(k) : k;
            return [key, toState(x, guide?.[key])];
          }),
      );
    if (block) return body(isObj(g) ? g : undefined, true);
    if (isBlockList(g)) return [body(isObj(g[0]) ? g[0] : undefined, true)];
    if (isObj(g)) return body(g, false);
    return [body(undefined, true)]; // no state to go by: a block
  }
  // The API sends 64-bit numbers as strings.
  if (typeof g === "number" && typeof v === "string" && v.trim() !== "" && !Number.isNaN(Number(v))) return Number(v);
  return v;
}

/** A single nested block: a list of at most one object. */
const isBlockList = (v: unknown): v is unknown[] => Array.isArray(v) && v.length <= 1 && (v.length === 0 || isObj(v[0]));

/** The state's value with the edit (before → after, in the API's shape)
 *  applied to it: only what the edit changed, so the API's defaults that the
 *  state doesn't have don't show as changes. List elements are matched by
 *  position. */
function applyEdit(state: unknown, before: unknown, after: unknown, block = false): unknown {
  if (same(before, after)) return state;
  if (after === undefined) return undefined;
  if (isObj(before) && isObj(after) && (isObj(state) || isBlockList(state))) {
    const wrapped = !isObj(state);
    const guide = wrapped ? (state as unknown[])[0] : state;
    const g = isObj(guide) ? guide : undefined;
    const snakeKeys = wrapped || block;
    const out: Record<string, unknown> = { ...g };
    for (const k of new Set([...Object.keys(before), ...Object.keys(after)])) {
      const key = g && k in g ? k : snakeKeys ? snake(k) : k;
      if (after[k] === undefined) delete out[key];
      else out[key] = applyEdit(g?.[key], before[k], after[k]);
    }
    return wrapped ? [out] : out;
  }
  if (Array.isArray(before) && Array.isArray(after) && Array.isArray(state)) {
    return after.map((e, i) => (i < before.length && i < state.length ? applyEdit(state[i], before[i], e, true) : toState(e, state[i], true)));
  }
  return toState(after, state, block);
}

/** The changed fields Terraform has a value for: the next apply sets each
 *  back, if the configuration sets it. A field whose state already has the
 *  edit's value isn't one. before is the resource as the API has it now. */
export function drift(r: TFResource, changed: string[], after: Obj, before: Obj): { drift: Drift[]; unknown: string[] } {
  const out: Drift[] = [];
  const unknown: string[] = [];
  for (const f of changed) {
    const alias = aliases[r.type]?.[f];
    const a = alias?.attribute ?? snake(f);
    if (!(a in r.attributes)) {
      unknown.push(f);
      continue;
    }
    const from = r.attributes[a];
    const keep = applyEdit(from, alias ? pick(before[f], alias.path) : before[f], alias ? pick(after[f], alias.path) : after[f]);
    if (!same(from, keep)) out.push({ field: f, attribute: a, from, to: after[f], keep });
  }
  return { drift: out, unknown };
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
