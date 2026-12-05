// The catalog (GET api/v1/catalog) describes every resource type the console
// manages: gcp-local's from Google's discovery documents, aws-local's from
// AWS's Smithy models. These functions turn it into URLs, identities, table
// columns and form fields. A GCP method is an HTTP call ({http, path}); an
// AWS method is a service operation ({op}), which lib/aws.ts knows how to call.

export interface Query {
  name: string;
  required?: boolean;
  description?: string;
}

export interface HttpMethod {
  http: string;
  path: string; // "/v1/projects/{projectsId}/topics/{topicsId}"
  query?: Query[];
  body?: string;
}

/** An AWS operation, with the names of its input and output shapes. */
export interface OpMethod {
  op: string; // "CreateQueue"
  body?: string; // the input's shape
  output?: string; // the output's shape
  tokenIn?: string; // a list's input member that takes the page token
  tokenOut?: string; // and the output member that gives the next one
  defaults?: Record<string, unknown>; // input members every call sets
}

export type Method = HttpMethod | OpMethod;

export function isOp(m: Method | undefined): m is OpMethod {
  return !!m && "op" in m;
}

/** A method as an HTTP call, or undefined for an operation or none. */
export function http(m: Method | undefined): HttpMethod | undefined {
  return m && "path" in m ? m : undefined;
}

export interface Type {
  key: string; // "projects.topics"
  name: string; // "topics"
  parent: string; // key of the type it lives under, or ""
  schema: string;
  items: string; // the list response's field holding the resources
  methods: Record<string, Method>;
  // AWS types only: id is the input member that names one resource, itemId
  // the same thing in a list item when the list calls it something else;
  // unwrap is the get output's member that holds the resource; kv says the
  // update sets one attribute per call (AttributeName and AttributeValue).
  id?: string;
  itemId?: string;
  unwrap?: string;
  kv?: boolean;
}

/** Whether a type is an AWS one, worked through operations. */
export function isAws(t: Type): boolean {
  return t.id !== undefined;
}

export interface Service {
  name: string;
  title: string;
  types: Type[];
}

export interface Schema {
  id?: string;
  type?: string;
  description?: string;
  properties?: Record<string, Schema>;
  required?: string[];
  items?: Schema;
  additionalProperties?: Schema;
  $ref?: string;
  enum?: string[];
  format?: string;
  readOnly?: boolean;
}

export interface Catalog {
  services: Service[];
  schemas: Record<string, Record<string, Schema>>;
}

export type Params = Record<string, string>;

const projectParams = new Set(["projectsId", "project", "projectId"]);
const locationParams = new Set(["locationsId", "location", "region", "zone"]);

/** The {placeholders} of a path, in order. */
export function placeholders(path: string): string[] {
  return [...path.matchAll(/\{(\w+)\}/g)].map((m) => m[1]);
}

export function isProjectParam(p: string) {
  return projectParams.has(p);
}

export function isLocationParam(p: string) {
  return locationParams.has(p);
}

/** Fills a path's placeholders, escaping each value as one segment. A
 *  missing value throws: a request to a half-filled path would be wrong. */
export function fillPath(path: string, params: Params, project: string): string {
  return path.replace(/\{(\w+)\}/g, (_, p: string) => {
    const v = isProjectParam(p) ? project : params[p];
    if (v === undefined || v === "") throw new Error(`No value for ${p} in ${path}`);
    return encodeURIComponent(v);
  });
}

/** The path a type's methods share before the version: "/storage/v1/" for
 *  "/storage/v1/b/{bucket}", "/v1/" for "/v1/projects/...". */
export function apiRoot(path: string): string {
  const m = path.match(/^(.*?\/v\d+(?:beta\d+|alpha\d+)?\/)/);
  return m ? m[1] : "/";
}

/** A resource's parameters, read from a list item: its full name matched
 *  against the get path ("projects/p/topics/t"), else the parent's params
 *  with the item's own fields (name, id, entity) for the rest. */
export function itemParams(t: Type, item: Record<string, unknown>, parent: Params): Params {
  if (isAws(t)) return { ...parent, [t.id!]: String(item[t.itemId ?? t.id!] ?? "") };
  const get = http(t.methods.get ?? t.methods.delete ?? t.methods.patch);
  if (!get) return { ...parent };
  const rel = get.path.slice(apiRoot(get.path).length);
  const names = placeholders(rel);
  const name = typeof item.name === "string" ? item.name : "";
  const pattern = rel
    .split(/(\{\w+\})/)
    .map((part) => (/^\{\w+\}$/.test(part) ? "([^/]+)" : part.replace(/[.*+?^$()|[\]\\{}]/g, "\\$&")))
    .join("");
  const m = name.match(new RegExp("^" + pattern + "$"));
  const out: Params = { ...parent };
  if (m) {
    names.forEach((p, i) => (out[p] = decodeURIComponent(m[i + 1])));
    return out;
  }
  names.forEach((p, i) => {
    const last = i === names.length - 1;
    if (out[p] !== undefined && !last) return;
    const own = item[p];
    const ref = referenceId(item, p);
    if (ref !== undefined) out[p] = ref;
    else if (typeof own === "string" || typeof own === "number") out[p] = String(own);
    else if (last) {
      const id = item.name ?? item.id;
      if (id !== undefined) out[p] = String(id).startsWith("projects/") ? String(id).split("/").pop()! : String(id);
    }
  });
  return out;
}

/** A path placeholder's value from an item's reference, as BigQuery's
 *  resources carry their ids: datasetsId from datasetReference.datasetId. */
export function referenceId(item: Record<string, unknown>, placeholder: string): string | undefined {
  const one = placeholder.replace(/sId$/, "");
  const ref = item[one + "Reference"];
  const id = ref && typeof ref === "object" ? (ref as Record<string, unknown>)[one + "Id"] : undefined;
  return typeof id === "string" ? id : undefined;
}

/** A new resource's body when it names itself in a reference (a BigQuery
 *  dataset's datasetReference): the project and parents filled in, its own
 *  id left to fill. null for a type that has no such field. */
export function referenceStart(t: Type, props: Record<string, unknown>, params: Params, project: string): Record<string, unknown> | null {
  const own = idParam(t);
  const key = own.replace(/sId$/, "") + "Reference";
  if (!own || !(key in props)) return null;
  const get = http(t.methods.get ?? t.methods.delete ?? t.methods.patch);
  const ref: Record<string, string> = { projectId: project };
  for (const p of get ? placeholders(get.path) : []) {
    if (!isProjectParam(p) && p !== own && params[p]) ref[p.replace(/sId$/, "Id")] = params[p];
  }
  ref[own.replace(/sId$/, "Id")] = "";
  return { [key]: ref };
}

/** The last placeholder of the get path: what identifies a resource within
 *  its parent. */
export function idParam(t: Type): string {
  if (isAws(t)) return t.id!;
  const get = http(t.methods.get ?? t.methods.delete ?? t.methods.patch);
  const ps = get ? placeholders(get.path) : [];
  return ps[ps.length - 1] ?? "";
}

/** The params a type's list call needs besides the project, and which of
 *  them are locations (listed across every known location when unset). */
export function listNeeds(t: Type): { params: string[]; locations: string[] } {
  const list = http(t.methods.list);
  if (!list) return { params: [], locations: [] };
  const ps = placeholders(list.path).filter((p) => !isProjectParam(p));
  return { params: ps, locations: ps.filter(isLocationParam) };
}

/** A list call's URL: its path and the query it needs (Storage and Cloud SQL
 *  name the project in the query). */
export function listURL(t: Type, params: Params, project: string, extra: Record<string, string> = {}): string {
  const m = http(t.methods.list)!;
  const q = new URLSearchParams();
  for (const qp of m.query ?? []) {
    if (qp.required && isProjectParam(qp.name)) q.set(qp.name, project);
  }
  for (const [k, v] of Object.entries(extra)) q.set(k, v);
  const s = q.toString();
  return fillPath(m.path, params, project) + (s ? "?" + s : "");
}

/** The schema a $ref names, within one service. */
export function resolve(cat: Catalog, service: string, s: Schema | undefined): Schema | undefined {
  let cur = s;
  for (let i = 0; cur?.$ref && i < 10; i++) cur = cat.schemas[service]?.[cur.$ref];
  return cur;
}

export function isOutputOnly(s: Schema | undefined): boolean {
  if (!s) return false;
  return !!s.readOnly || /^\s*(\[Output only\]|Output only\b|Output-only\b)/i.test(s.description ?? "");
}

/** A field's type, as the docs panel shows it: "string", "Topic",
 *  "map of string", "list of Rule". */
export function typeLabel(s: Schema | undefined): string {
  if (!s) return "";
  if (s.$ref) return s.$ref;
  if (s.type === "array") return "list of " + typeLabel(s.items);
  if (s.type === "object" && s.additionalProperties) return "map of " + typeLabel(s.additionalProperties);
  if (s.enum) return "enum";
  if (s.format === "int64" || s.format === "uint64") return "integer";
  return s.type ?? "";
}

export function firstSentence(s = ""): string {
  const t = s.replace(/\s+/g, " ").trim();
  const i = t.indexOf(". ");
  return i >= 0 ? t.slice(0, i + 1) : t;
}

/** The columns a resource list shows: its name, then up to four short
 *  top-level fields the items actually have (state, location, type…), in
 *  the order people look for them. */
export function columns(items: Record<string, unknown>[], max = 4, skip: string[] = []): string[] {
  const prefer = ["state", "status", "location", "region", "zone", "locationId", "type", "kind", "storageClass", "databaseVersion", "dnsName", "topic", "schedule", "tier", "network", "purpose", "createTime", "timeCreated", "creationTimestamp"];
  const seen = new Map<string, number>();
  for (const it of items) {
    for (const [k, v] of Object.entries(it)) {
      if (skip.includes(k) || k === "name" || k === "id" || k === "selfLink" || k === "etag" || k === "kind" && typeof v === "string" && v.includes("#")) continue;
      if (typeof v === "string" && v.length <= 80 || typeof v === "number" || typeof v === "boolean") seen.set(k, (seen.get(k) ?? 0) + 1);
    }
  }
  const keys = [...seen.keys()];
  keys.sort((a, b) => rank(a) - rank(b) || (seen.get(b)! - seen.get(a)!) || a.localeCompare(b));
  return keys.slice(0, max);
  function rank(k: string) {
    const i = prefer.indexOf(k);
    return i < 0 ? prefer.length : i;
  }
}

/** A list item's display name: the last part of its name, else its id. */
export function displayName(item: Record<string, unknown>): string {
  for (const [k, v] of Object.entries(item)) {
    // BigQuery's: a dataset's id is "project:dataset"; its datasetReference has the dataset's own.
    const id = k.endsWith("Reference") && v && typeof v === "object" ? (v as Record<string, unknown>)[k.replace(/Reference$/, "Id")] : undefined;
    if (typeof id === "string") return id;
  }
  const n = item.name ?? item.displayName ?? item.id ?? item.entity ?? "";
  return String(n).split("/").pop() || String(n);
}

/** A cell's text: short values as they are, long ones as their last path
 *  part (a topic's full name shows as its id). */
export function cellText(v: unknown): string {
  if (v === undefined || v === null) return "";
  if (typeof v === "string") return v.startsWith("projects/") ? v.split("/").pop()! : v;
  return String(v);
}

/** What creating a resource of a type takes: the ids that go in its path or
 *  query (a topic's topicsId, a secret's secretId), and whether its body
 *  carries a name instead (buckets, Compute resources, SQL instances). */
export function createNeeds(t: Type, parent: Params): { method: string; ids: string[]; queryIds: string[]; optionalIds: string[]; nameInBody: boolean } | null {
  const name = t.methods.create ? "create" : t.methods.insert ? "insert" : "";
  if (!name) return null;
  const m = http(t.methods[name]);
  // An operation takes its ids in its body, which the editor holds.
  if (!m) return { method: name, ids: [], queryIds: [], optionalIds: [], nameInBody: false };
  const ids = placeholders(m.path).filter((p) => !isProjectParam(p) && parent[p] === undefined);
  const idQuery = (m.query ?? []).filter((q) => !isProjectParam(q.name) && /Id$/.test(q.name) && !notIds.has(q.name));
  const queryIds = idQuery.filter((q) => q.required).map((q) => q.name);
  const optionalIds = idQuery.filter((q) => !q.required).map((q) => q.name);
  return { method: name, ids, queryIds, optionalIds, nameInBody: ids.length + queryIds.length + optionalIds.length === 0 };
}

// Query params named like ids that aren't the new resource's.
const notIds = new Set(["requestId", "clientOperationId"]);

/** The URL of a create call. */
export function createURL(t: Type, method: string, params: Params, project: string, queryValues: Params): string {
  const m = http(t.methods[method])!;
  const q = new URLSearchParams();
  for (const qp of m.query ?? []) {
    if (qp.required && isProjectParam(qp.name)) q.set(qp.name, project);
    else if (queryValues[qp.name]) q.set(qp.name, queryValues[qp.name]);
  }
  const s = q.toString();
  return fillPath(m.path, params, project) + (s ? "?" + s : "");
}

/** The types that live under a type (a bucket's objects, a job's
 *  executions). */
export function children(svc: Service, key: string): Type[] {
  return svc.types.filter((t) => t.parent === key);
}

export function findType(cat: Catalog, service: string, key: string): { svc: Service; type: Type } | null {
  const svc = cat.services.find((s) => s.name === service);
  const type = svc?.types.find((t) => t.key === key);
  return svc && type ? { svc, type } : null;
}

/** "keyRings.cryptoKeys" → "crypto keys"; the label a type's list has. */
export function typeTitle(t: Type): string {
  return t.name.replace(/([a-z])([A-Z])/g, "$1 $2").toLowerCase();
}

/** "3 topics", "1 topic", "1 index": a count of a type's resources. */
export function countOf(n: number, t: Type): string {
  const plural = typeTitle(t);
  if (n !== 1) return `${n} ${plural}`;
  return `1 ${singular(plural)}`;
}

/** A type's title for one resource: "key rings" → "key ring". */
export function singular(plural: string): string {
  if (/ies$/.test(plural)) return plural.replace(/ies$/, "y");
  // Not every "-ses" (databases): AWS's two, by name.
  if (/(alias|bus)es$/.test(plural)) return plural.replace(/es$/, "");
  if (/(ss|x|ch|sh)es$/.test(plural)) return plural.replace(/es$/, "");
  return plural.replace(/s$/, "");
}
