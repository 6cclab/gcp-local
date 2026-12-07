// design-studio: local-stack / Console {"screen":"aws-logs"}
// CloudWatch Logs: a filter pattern, the events of every log group that match
// it, and one event's JSON.

import { useState } from "react";
import { api, useFetch } from "../api";
import { JsonViewer } from "@/components/code-editor";
import { LogExplorer, rangeMinutes, rangeText, type LogRange } from "@/components/log-explorer";
import { Empty } from "@/components/ui/empty";
import { useApp } from "../App";
import { awsClock, logsPath, type AwsLogEntry } from "../lib/awslogs";
import { scopeLabel } from "../lib/routes";
import { navigate } from "../ui";

export function AwsLogs({ filter }: { filter: string }) {
  const { scope } = useApp();
  const [range, setRange] = useState<LogRange>("1h");
  const [draft, setDraft] = useState(filter);
  const [sel, setSel] = useState(0);
  const [n, setN] = useState(0); // Run query re-runs the same filter
  const entries = useFetch(
    () => api<{ entries: AwsLogEntry[]; groups: number }>(logsPath(scope, { filter, since: Date.now() - rangeMinutes[range] * 60_000, limit: 200 })),
    [JSON.stringify(scope), filter, range, n],
  );
  const list = entries.data?.entries ?? [];
  const run = () => {
    setSel(0);
    if (draft === filter) setN((x) => x + 1);
    else navigate({ page: "logs", scope, filter: draft });
  };
  return (
    <LogExplorer
      crumb={`${scopeLabel(scope)} / CloudWatch Logs`}
      description={`${filter ? "Events matching the filter pattern" : "Every event"}, ${rangeText[range]}${entries.data ? `, across ${entries.data.groups === 1 ? "1 log group" : `${entries.data.groups} log groups`}` : ""}`}
      range={range}
      onRange={setRange}
      query={{ label: "Filter pattern", placeholder: "?ERROR ?Exception", value: draft, onChange: setDraft, onRun: run }}
      columns={["time", "group", "stream", "message"]}
      entries={list}
      rowKey={(e, i) => e.id || i}
      cells={(e) => [
        { text: awsClock(e.timestamp), className: "text-faint tabular-nums" },
        { text: e.group, className: "text-muted-foreground" },
        { text: e.stream, className: "text-muted-foreground" },
        { text: e.message.replace(/\s+$/, "") },
      ]}
      selected={sel}
      onSelect={setSel}
      error={entries.error}
      empty={entries.data && list.length === 0 && <Empty>No events match in the {rangeText[range]}.</Empty>}
      tableLabel="Log events"
      detailTitle="Event"
      detailMeta="FilteredLogEvent"
      detail={list[sel] && <JsonViewer value={list[sel]} label="Log event" />}
    />
  );
}
