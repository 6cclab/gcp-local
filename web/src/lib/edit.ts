// The generic editor's rules: what an edit changed, the request that saves
// it, and what the schema says is wrong with it.

import { type Catalog, type Schema, type Type, http, isOutputOnly, resolve, typeLabel } from "./catalog";

export type Obj = Record<string, unknown>;

/** The top-level fields whose values differ (added, changed or removed). */
export function changedFields(before: Obj, after: Obj): string[] {
  const keys = new Set([...Object.keys(before), ...Object.keys(after)]);
  return [...keys].filter((k) => JSON.stringify(before[k]) !== JSON.stringify(after[k])).sort();
}

/** Fields an API sends back with every resource to guard concurrent
 *  changes; a patch sends them back unchanged. */
const guards = ["etag", "fingerprint", "labelFingerprint", "metageneration"];

export interface SaveRequest {
  method: string; // HTTP method
  query: Record<string, string>;
  body: Obj;
}

/** How to save an edit: a PATCH with the changed fields (and an updateMask
 *  when the API takes one), else a PUT with the whole resource. */
export function saveRequest(cat: Catalog, service: string, t: Type, before: Obj, after: Obj): SaveRequest | null {
  const changed = changedFields(before, after);
  if (changed.length === 0) return null;
  const patch = http(t.methods.patch);
  if (patch) {
    const body: Obj = {};
    for (const k of changed) body[k] = after[k] === undefined ? null : after[k];
    for (const g of guards) if (before[g] !== undefined && body[g] === undefined) body[g] = before[g];
    // Pub/Sub, IAM and Spanner wrap the resource with its mask:
    // {"subscription": {...}, "updateMask": "ackDeadlineSeconds"}.
    const wrapper = patch.body && patch.body !== t.schema ? cat.schemas[service]?.[patch.body] : undefined;
    const field = Object.entries(wrapper?.properties ?? {}).find(([, p]) => p.$ref === t.schema)?.[0];
    if (field) {
      if (before.name !== undefined) body.name = before.name;
      const out: Obj = { [field]: body };
      if (wrapper?.properties?.updateMask) out.updateMask = changed.join(",");
      return { method: patch.http, query: {}, body: out };
    }
    const query: Record<string, string> = {};
    if (patch.query?.some((q) => q.name === "updateMask")) query.updateMask = changed.join(",");
    return { method: patch.http, query, body };
  }
  const update = http(t.methods.update);
  if (update) return { method: update.http, query: {}, body: after };
  return null;
}

export interface Problem {
  path: string;
  message: string;
}

/** Problems the schema can see before the API does: fields it doesn't
 *  have, values of the wrong kind, and output-only fields changed. */
export function validate(cat: Catalog, service: string, schemaName: string, value: unknown, before?: Obj): Problem[] {
  const out: Problem[] = [];
  const root = cat.schemas[service]?.[schemaName];
  if (!root) return out;
  if (typeof value !== "object" || value === null || Array.isArray(value)) return [{ path: "", message: "The resource has to be a JSON object." }];
  walk(root, value, "", 0);
  if (before) {
    for (const k of changedFields(before, value as Obj)) {
      if (isOutputOnly(resolve(cat, service, root.properties?.[k]))) out.push({ path: k, message: `${k} is output only: the API sets it.` });
    }
  }
  return out;

  function walk(s: Schema | undefined, v: unknown, path: string, depth: number) {
    s = resolve(cat, service, s);
    if (!s || v === null || depth > 12) return;
    const want = s.type;
    const label = path || "the resource";
    if (want === "object" || s.properties) {
      if (typeof v !== "object" || Array.isArray(v)) return out.push({ path, message: `${label} should be an object.` });
      for (const r of s.required ?? []) {
        if (!(r in (v as Obj))) out.push({ path: path ? `${path}.${r}` : r, message: `${r} is required.` });
      }
      for (const [k, sub] of Object.entries(v as Obj)) {
        const p = path ? `${path}.${k}` : k;
        if (s.properties) {
          if (!(k in s.properties)) {
            if (!s.additionalProperties) out.push({ path: p, message: `${s.id ?? schemaName} has no field ${k}.` });
            else walk(s.additionalProperties, sub, p, depth + 1);
          } else walk(s.properties[k], sub, p, depth + 1);
        } else if (s.additionalProperties) walk(s.additionalProperties, sub, p, depth + 1);
      }
      return;
    }
    if (want === "array") {
      if (!Array.isArray(v)) return out.push({ path, message: `${label} should be a list.` });
      v.forEach((e, i) => walk(s!.items, e, `${path}[${i}]`, depth + 1));
      return;
    }
    if (want === "string") {
      if (typeof v !== "string") out.push({ path, message: `${label} should be a string${s.format === "int64" ? " (a number in quotes)" : ""}.` });
      else if (s.enum && !s.enum.includes(v)) out.push({ path, message: `${label} should be one of ${s.enum.join(", ")}.` });
      return;
    }
    if (want === "integer" || want === "number") {
      if (typeof v !== "number") out.push({ path, message: `${label} should be a number.` });
      return;
    }
    if (want === "boolean" && typeof v !== "boolean") out.push({ path, message: `${label} should be true or false.` });
  }
}

/** The top-level field a line of pretty-printed JSON belongs to (two-space
 *  indent, as JSON.stringify(v, null, 2) writes it). */
export function fieldAtLine(text: string, line: number): string {
  const lines = text.split("\n");
  for (let i = Math.min(line, lines.length - 1); i >= 0; i--) {
    const m = lines[i].match(/^ {2}"([^"]+)"\s*:/);
    if (m) return m[1];
    if (/^\S/.test(lines[i]) && i < line) return "";
  }
  return "";
}

/** The lines of the edited text that differ from the original, by line
 *  number: the gutter marks them. */
export function changedLines(before: string, after: string): Set<number> {
  const a = before.split("\n");
  const b = after.split("\n");
  const out = new Set<number>();
  // Lines kept at the start and the end are unchanged; everything between
  // them is new. Good enough for the edits people make by hand.
  let start = 0;
  while (start < a.length && start < b.length && a[start] === b[start]) start++;
  let endA = a.length - 1;
  let endB = b.length - 1;
  while (endA >= start && endB >= start && a[endA] === b[endB]) {
    endA--;
    endB--;
  }
  for (let i = start; i <= endB; i++) out.add(i);
  return out;
}

export interface FieldDoc {
  name: string;
  type: string;
  doc: string;
  outputOnly: boolean;
}

/** The fields of a schema with their docs, for the panel beside the editor. */
export function fieldDocs(cat: Catalog, service: string, schemaName: string): FieldDoc[] {
  const s = cat.schemas[service]?.[schemaName];
  return Object.entries(s?.properties ?? {}).map(([name, p]) => {
    const r = resolve(cat, service, p);
    const outputOnly = isOutputOnly(p) || isOutputOnly(r);
    return { name, type: typeLabel(p) + (outputOnly ? " · output only" : ""), doc: (p.description ?? r?.description ?? "").replace(/\s+/g, " ").trim(), outputOnly };
  });
}

/** Strips the fields a create can't take (output only) from a resource, to
 *  start a new one from it. */
export function writable(cat: Catalog, service: string, schemaName: string, v: Obj): Obj {
  const props = cat.schemas[service]?.[schemaName]?.properties ?? {};
  const out: Obj = {};
  for (const [k, x] of Object.entries(v)) {
    if (!isOutputOnly(props[k]) && !isOutputOnly(resolve(cat, service, props[k]))) out[k] = x;
  }
  return out;
}

/** Tokens of one line of JSON, for highlighting: keys, strings, other
 *  values and punctuation. */
export function tokens(line: string): { t: string; c: string }[] {
  const out: { t: string; c: string }[] = [];
  const re = /("(?:[^"\\]|\\.)*")(\s*:)?|(-?\d+(?:\.\d+)?(?:[eE][+-]?\d+)?|true|false|null)|([^"\d\-tfn]+|.)/g;
  for (const m of line.matchAll(re)) {
    if (m[1]) {
      out.push({ t: m[1], c: m[2] ? "k" : "s" });
      if (m[2]) out.push({ t: m[2], c: "p" });
    } else if (m[3]) out.push({ t: m[3], c: "v" });
    else out.push({ t: m[0], c: "p" });
  }
  return out;
}
