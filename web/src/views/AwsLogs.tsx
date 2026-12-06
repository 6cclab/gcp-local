// design-studio: local-stack / Console {"screen":"aws-logs"}
// CloudWatch Logs: a filter pattern, the events of every log group that match
// it, and one event's JSON.

import { useState } from "react";
import { api, useFetch } from "../api";
import { JsonViewer } from "@/components/code-editor";
import { Segmented } from "@/components/segmented";
import { useApp } from "../App";
import { awsClock, logsPath, type AwsLogEntry } from "../lib/awslogs";
import { scopeLabel } from "../lib/routes";
import { navigate } from "../ui";

type Range = "15m" | "1h" | "24h";
const minutes: Record<Range, number> = { "15m": 15, "1h": 60, "24h": 1440 };
const rangeText: Record<Range, string> = { "15m": "last 15 minutes", "1h": "last hour", "24h": "last 24 hours" };

export function AwsLogs({ filter }: { filter: string }) {
  const { scope } = useApp();
  const [range, setRange] = useState<Range>("1h");
  const [draft, setDraft] = useState(filter);
  const [sel, setSel] = useState(0);
  const [n, setN] = useState(0); // Run query re-runs the same filter
  const entries = useFetch(
    () => api<{ entries: AwsLogEntry[]; groups: number }>(logsPath(scope, { filter, since: Date.now() - minutes[range] * 60_000, limit: 200 })),
    [JSON.stringify(scope), filter, range, n],
  );
  const list = entries.data?.entries ?? [];
  const run = () => {
    setSel(0);
    if (draft === filter) setN((x) => x + 1);
    else navigate({ page: "logs", scope, filter: draft });
  };
  return (
    <main className="main">
      <div className="head">
        <div>
          <div className="crumb">{scopeLabel(scope)} / CloudWatch Logs</div>
          <h1>Logs</h1>
          <p>
            {filter ? "Events matching the filter pattern" : "Every event"}, {rangeText[range]}
            {entries.data ? `, across ${entries.data.groups === 1 ? "1 log group" : `${entries.data.groups} log groups`}` : ""}
          </p>
        </div>
        <div className="spacer"></div>
        <Segmented label="Time range" options={[["15m", "15 min"], ["1h", "1 h"], ["24h", "24 h"]]} value={range} onChange={setRange} />
      </div>
      <div className="qbar">
        <div className="input mono">
          <input
            aria-label="Filter pattern"
            value={draft}
            placeholder="?ERROR ?Exception"
            onChange={(e) => setDraft(e.target.value)}
            onKeyDown={(e) => e.key === "Enter" && run()}
          />
        </div>
        <button className="btn primary" style={{ height: 36 }} onClick={run}>Run query</button>
      </div>
      <div className="lg">
        <section className="panel">
          <div className="table scroll">
            <div className="tr th">
              <span>time</span>
              <span>group</span>
              <span>stream</span>
              <span>message</span>
            </div>
            {list.map((e, i) => (
              <div key={e.id || i} className={"tr click" + (i === sel ? " sel" : "")} onClick={() => setSel(i)}>
                <span className="mono faint num">{awsClock(e.timestamp)}</span>
                <span className="mono muted ell">{e.group}</span>
                <span className="mono muted ell">{e.stream}</span>
                <span className="mono ell">{e.message.replace(/\s+$/, "")}</span>
              </div>
            ))}
            {entries.error && <div className="empty err">{entries.error}</div>}
            {entries.data && list.length === 0 && <div className="empty">No events match in the {rangeText[range]}.</div>}
          </div>
        </section>
        <section className="panel">
          <div className="ph">
            <h2>Event</h2>
            <span className="meta">FilteredLogEvent</span>
          </div>
          {list[sel] && <JsonViewer value={list[sel]} label="Log event" />}
        </section>
      </div>
    </main>
  );
}
