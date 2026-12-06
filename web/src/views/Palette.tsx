// ⌘K: jump to a service or a resource type by name. It loads the first time
// it opens: cmdk, and the dialog code it brings, are only needed then.

import { FlameIcon, ListTreeIcon, ScrollTextIcon, type LucideIcon } from "lucide-react";
import { useMemo, useState } from "react";
import { Command, CommandDialog, CommandEmpty, CommandGroup, CommandInput, CommandItem, CommandList, CommandShortcut } from "@/components/ui/command";
import { useApp } from "../App";
import type { Route } from "../lib/routes";
import { meta } from "../lib/services";
import { navigate } from "../ui";

export default function Palette({ onClose }: { onClose: () => void }) {
  const { catalog, scope, cloud } = useApp();
  const [q, setQ] = useState("");
  const items = useMemo(() => {
    const out: { label: string; hint: string; icon: LucideIcon; to: Route }[] = [];
    for (const s of catalog.services) {
      const m = meta(s.name);
      out.push({ label: m.title, hint: m.api, icon: m.icon, to: { page: "service", scope, service: s.name } });
      for (const t of s.types) {
        if (t.parent) continue;
        out.push({ label: `${m.title}: ${t.name}`, hint: t.key, icon: m.icon, to: { page: "list", scope, service: s.name, type: t.key, params: {} } });
      }
    }
    if (cloud === "gcp") out.push({ label: "Firestore: documents", hint: "documents", icon: FlameIcon, to: { page: "documents", scope, database: "(default)", path: "" } });
    if (cloud === "gcp") out.push({ label: "Realtime Database: data", hint: "database", icon: ListTreeIcon, to: { page: "realtime", scope, instance: "", path: "", key: "" } });
    out.push({ label: "Logs", hint: cloud === "gcp" ? "logging" : "logs", icon: ScrollTextIcon, to: { page: "logs", scope, filter: "" } });
    const words = q.toLowerCase().split(/\s+/).filter(Boolean);
    return out.filter((i) => words.every((w) => (i.label + " " + i.hint).toLowerCase().includes(w))).slice(0, 12);
  }, [catalog, scope, cloud, q]);
  const go = (to: Route) => {
    onClose();
    navigate(to);
  };
  // The list is filtered here, by every word, so cmdk's own fuzzy filter is off.
  return (
    <CommandDialog open onOpenChange={(open) => !open && onClose()} title="Search" description="Jump to a service or a resource type.">
      <Command shouldFilter={false}>
        <CommandInput autoFocus value={q} onValueChange={setQ} placeholder="Service or resource type" aria-label="Service or resource type" />
        <CommandList>
          <CommandEmpty>Nothing matches "{q}".</CommandEmpty>
          <CommandGroup>
            {items.map((i) => (
              <CommandItem key={i.label} value={i.label} onSelect={() => go(i.to)}>
                <i.icon />
                <span className="truncate">{i.label}</span>
                <CommandShortcut>{i.hint}</CommandShortcut>
              </CommandItem>
            ))}
          </CommandGroup>
        </CommandList>
      </Command>
    </CommandDialog>
  );
}
