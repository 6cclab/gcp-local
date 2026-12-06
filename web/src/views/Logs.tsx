// design-studio: local-stack / Console {"screen":"logs"}
// Cloud Logging: a filter, the entries it matches, and one entry's JSON.

import { useState } from "react";
import { gcp, useFetch } from "../api";
import { JsonViewer } from "@/components/code-editor";
import { LogExplorer, rangeMinutes, rangeText, severityClass, type LogRange } from "@/components/log-explorer";
import { Empty } from "@/components/ui/empty";
import { useApp } from "../App";
import { clock, message, source, withSince, type LogEntry } from "../lib/logs";
import { navigate } from "../ui";

export function Logs({ filter }: { filter: string }) {
  const { project, scope } = useApp();
  const [range, setRange] = useState<LogRange>("1h");
  const [draft, setDraft] = useState(filter);
  const [sel, setSel] = useState(0);
  const [n, setN] = useState(0); // Run query re-runs the same filter
  const entries = useFetch(
    () => gcp<{ entries?: LogEntry[] }>("logging", "/v2/entries:list", "POST", {
      resourceNames: [`projects/${project}`], filter: withSince(filter, new Date(Date.now() - rangeMinutes[range] * 60_000)), orderBy: "timestamp desc", pageSize: 200,
    }),
    [project, filter, range, n],
  );
  const list = entries.data?.entries ?? [];
  const run = () => {
    setSel(0);
    if (draft === filter) setN((x) => x + 1);
    else navigate({ page: "logs", scope, filter: draft });
  };
  return (
    <LogExplorer
      crumb={`${project} / Cloud Logging`}
      description={`${filter ? "Entries matching the filter" : "Every entry"}, ${rangeText[range]}`}
      range={range}
      onRange={setRange}
      query={{ label: "Logging filter", placeholder: 'resource.type="cloud_run_revision" severity>=WARNING', value: draft, onChange: setDraft, onRun: run }}
      columns={["time", "severity", "source", "message"]}
      entries={list}
      rowKey={(e, i) => e.insertId ?? i}
      cells={(e) => [
        { text: clock(e.timestamp), className: "text-faint tabular-nums" },
        { text: e.severity ?? "DEFAULT", className: `text-xs ${severityClass(e.severity ?? "DEFAULT")}` },
        { text: source(e), className: "text-muted-foreground" },
        { text: message(e) },
      ]}
      selected={sel}
      onSelect={setSel}
      error={entries.error}
      empty={entries.data && list.length === 0 && <Empty>No entries match in the {rangeText[range]}.</Empty>}
      tableLabel="Log entries"
      detailTitle="Entry"
      detailMeta="LogEntry"
      detail={list[sel] && <JsonViewer value={list[sel]} label="Log entry" />}
    />
  );
}
