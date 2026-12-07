// Where things are in the text of a JSON document, read from its syntax tree
// (@lezer/json, the parser CodeMirror's JSON mode uses): the range a schema
// problem points at, so the editor can underline it, and the top-level field
// the cursor is in, for the docs beside the editor.

import type { SyntaxNode, Tree } from "@lezer/common";
import { parser } from "@lezer/json";

const valueNodes = new Set(["Object", "Array", "String", "Number", "True", "False", "Null"]);

export interface Range {
  from: number;
  to: number;
}

/** The segments of a problem's path: "pushConfig.attributes.a" or
 *  "items[2].name" → ["items", 2, "name"]. "" is the whole document. */
export function pathSegments(path: string): (string | number)[] {
  const out: (string | number)[] = [];
  for (const m of path.matchAll(/([^.[\]]+)|\[(\d+)\]/g)) out.push(m[2] !== undefined ? Number(m[2]) : m[1]);
  return out;
}

function topValue(tree: Tree): SyntaxNode | null {
  for (let c = tree.topNode.firstChild; c; c = c.nextSibling) if (valueNodes.has(c.name)) return c;
  return null;
}

function keyOf(text: string, prop: SyntaxNode): string | null {
  const k = prop.getChild("PropertyName");
  if (!k) return null;
  const raw = text.slice(k.from, k.to);
  try {
    return JSON.parse(raw);
  } catch {
    return raw.replace(/^"|"$/g, "");
  }
}

/** A property's value, or the node itself when it is a value. */
function valueOf(node: SyntaxNode): SyntaxNode | null {
  if (node.name !== "Property") return node;
  const v = node.lastChild;
  return v && valueNodes.has(v.name) ? v : null;
}

/** The property (for a key) or element (for an index) of a value. */
function childOf(text: string, node: SyntaxNode, seg: string | number): SyntaxNode | null {
  if (typeof seg === "number") {
    if (node.name !== "Array") return null;
    let i = 0;
    for (let c = node.firstChild; c; c = c.nextSibling) {
      if (!valueNodes.has(c.name)) continue;
      if (i++ === seg) return c;
    }
    return null;
  }
  if (node.name !== "Object") return null;
  for (let c = node.firstChild; c; c = c.nextSibling) if (c.name === "Property" && keyOf(text, c) === seg) return c;
  return null;
}

/** The text a problem at `path` points at. A field that's there: its whole
 *  `"key": value`. A field that isn't (one that's required): the key of
 *  the object it belongs in, or the document's opening brace. */
export function rangeOf(text: string, path: string, tree: Tree = parser.parse(text)): Range {
  const top = topValue(tree);
  if (!top) return { from: 0, to: Math.min(1, text.length) };
  let hit: SyntaxNode = top;
  for (const seg of pathSegments(path)) {
    const v = valueOf(hit);
    const next = v && childOf(text, v, seg);
    if (!next) {
      const key = hit.getChild("PropertyName");
      return key ? { from: key.from, to: key.to } : { from: hit.from, to: hit.from + 1 };
    }
    hit = next;
  }
  return { from: hit.from, to: hit.to };
}

/** Each problem with the range it points at, parsing the text once. */
export function problemRanges<P extends { path: string }>(text: string, problems: P[]): (P & Range)[] {
  if (problems.length === 0) return [];
  const tree = parser.parse(text);
  return problems.map((p) => ({ ...p, ...rangeOf(text, p.path, tree) }));
}

/** The top-level field the position is in: inside its `"key": value`, or
 *  on the indentation of the line it starts on. "" outside every field. */
export function fieldAt(text: string, pos: number): string {
  const top = topValue(parser.parse(text));
  if (!top || top.name !== "Object") return "";
  const lineStart = text.lastIndexOf("\n", pos - 1) + 1;
  const nl = text.indexOf("\n", pos);
  const lineEnd = nl === -1 ? text.length : nl;
  let sameLine = "";
  for (let c = top.firstChild; c; c = c.nextSibling) {
    if (c.name !== "Property") continue;
    if (pos >= c.from && pos <= c.to) return keyOf(text, c) ?? "";
    if (!sameLine && c.from >= lineStart && c.from <= lineEnd && pos < c.from) sameLine = keyOf(text, c) ?? "";
  }
  return sameLine;
}
