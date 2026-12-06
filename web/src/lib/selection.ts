// Which rows of a list are picked: messages to delete or ack, objects,
// items, resources.

import { useCallback, useState } from "react";

/** The set with the key added, or taken out if it was there. */
export function toggled<K>(set: ReadonlySet<K>, key: K): Set<K> {
  const next = new Set(set);
  if (next.has(key)) next.delete(key);
  else next.add(key);
  return next;
}

export function useSelection<K>() {
  const [sel, setSel] = useState<ReadonlySet<K>>(() => new Set());
  const toggle = useCallback((key: K) => setSel((s) => toggled(s, key)), []);
  const clear = useCallback(() => setSel(new Set()), []);
  return { sel, toggle, clear };
}
