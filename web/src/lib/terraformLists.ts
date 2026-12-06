import type { ListKey } from "./terraformFields";

interface Match {
  before: number;
  after: number;
}

interface ListDiff {
  added: number[];
  removed: number[];
  changed: Match[];
  matched: Match[];
}

/** Match by unique identity where available. Ambiguous identities and
 *  unkeyed elements use position among elements with the same key. */
export function diffLists(
  before: readonly unknown[],
  after: readonly unknown[],
  equal: (a: unknown, b: unknown) => boolean,
  key?: ListKey,
): ListDiff {
  const groups = new Map<string | undefined, { indices: number[]; used: number }>();
  after.forEach((value, index) => {
    const id = key?.(value);
    const group = groups.get(id) ?? { indices: [], used: 0 };
    group.indices.push(index);
    groups.set(id, group);
  });
  const result: ListDiff = { added: [], removed: [], changed: [], matched: [] };
  before.forEach((value, index) => {
    const group = groups.get(key?.(value));
    const next = group?.indices[group.used];
    if (next === undefined || !group) {
      result.removed.push(index);
      return;
    }
    group.used++;
    const pair = { before: index, after: next };
    result.matched.push(pair);
    if (!equal(value, after[next])) result.changed.push(pair);
  });
  result.added = [...groups.values()].flatMap(({ indices, used }) => indices.slice(used)).sort((a, b) => a - b);
  return result;
}
