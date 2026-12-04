// Paging a resource list. A list call may run in several locations, each
// with its own pages; a cursor is the next page to read of one of them.

import type { Params } from "./catalog";

export interface Cursor {
  params: Params; // the location the list call runs in
  token: string; // the page to read; "" is the first
}

/** One cursor at the first page of each location. */
export function firstCursors(sets: Params[]): Cursor[] {
  return sets.map((params) => ({ params, token: "" }));
}

/** What to read next, after reading each cursor's page: the cursors whose
 *  page named a next one. A page that failed (no entry) ends its location. */
export function nextCursors(read: Cursor[], tokens: (string | undefined)[]): Cursor[] {
  const out: Cursor[] = [];
  read.forEach((c, i) => {
    const token = tokens[i];
    if (token) out.push({ params: c.params, token });
  });
  return out;
}
