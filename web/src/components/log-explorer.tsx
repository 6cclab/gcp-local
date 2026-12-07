// The log screens' shared layout: a query bar, the entries that match it as
// a table, and the picked entry's JSON beside it. Cloud Logging and
// CloudWatch Logs differ in their columns, their rows and their query.

import type { ReactNode } from "react";
import { Page, PageHeader } from "@/components/page";
import { Segmented } from "@/components/segmented";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Empty } from "@/components/ui/empty";
import { Input } from "@/components/ui/input";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { cn } from "@/lib/utils";

export type LogRange = "15m" | "1h" | "24h";
export const rangeMinutes: Record<LogRange, number> = { "15m": 15, "1h": 60, "24h": 1440 };
export const rangeText: Record<LogRange, string> = { "15m": "last 15 minutes", "1h": "last hour", "24h": "last 24 hours" };
const rangeOptions: [LogRange, string][] = [["15m", "15 min"], ["1h", "1 h"], ["24h", "24 h"]];

/** The color of a severity's name; one the console doesn't color keeps the text's. */
export function severityClass(severity: string): string {
  switch (severity) {
    case "NOTICE":
      return "text-info";
    case "INFO":
    case "DEFAULT":
      return "text-muted-foreground";
    case "ERROR":
      return "text-destructive";
    case "WARNING":
      return "text-warn";
    default:
      return "";
  }
}

/** One cell of an entry's row. Every cell is set in the mono face. */
export interface LogCell {
  text: string;
  className?: string;
}

export function LogExplorer<E>({ crumb, description, range, onRange, query, columns, entries, rowKey, cells, selected, onSelect, error, empty, tableLabel, detailTitle, detailMeta, detail }: {
  crumb: ReactNode;
  description: ReactNode;
  range: LogRange;
  onRange: (r: LogRange) => void;
  /** The filter box: its accessible name, hint and text, and what Enter or Run query does. */
  query: { label: string; placeholder: string; value: string; onChange: (v: string) => void; onRun: () => void };
  /** The four column headings: time, then three more. */
  columns: [string, string, string, string];
  entries: E[];
  rowKey: (entry: E, index: number) => string | number;
  cells: (entry: E) => [LogCell, LogCell, LogCell, LogCell];
  selected: number;
  onSelect: (index: number) => void;
  error?: string;
  /** Shown when the query matched nothing. */
  empty?: ReactNode;
  tableLabel: string;
  detailTitle: string;
  detailMeta: string;
  /** The picked entry's JSON. */
  detail: ReactNode;
}) {
  return (
    <Page>
      <PageHeader crumb={crumb} title="Logs" description={description} actions={<Segmented label="Time range" options={rangeOptions} value={range} onChange={onRange} />} />
      <div className="flex items-center gap-2">
        <Input
          className="h-9 flex-1 font-mono"
          aria-label={query.label}
          value={query.value}
          placeholder={query.placeholder}
          onChange={(e) => query.onChange(e.target.value)}
          onKeyDown={(e) => e.key === "Enter" && query.onRun()}
        />
        <Button variant="default" className="h-9" onClick={query.onRun}>
          Run query
        </Button>
      </div>
      <div className="grid min-h-0 flex-1 grid-cols-[minmax(0,1fr)_420px] gap-3">
        <Card>
          <CardContent>
            <Table aria-label={tableLabel}>
              <colgroup>
                <col className="w-[94px]" />
                <col className="w-[88px]" />
                <col className="w-[162px]" />
                <col />
              </colgroup>
              <TableHeader>
                <TableRow className="h-[34px]">
                  {columns.map((c) => <TableHead key={c}>{c}</TableHead>)}
                </TableRow>
              </TableHeader>
              <TableBody>
                {entries.map((e, i) => (
                  <TableRow key={rowKey(e, i)} data-state={i === selected ? "selected" : undefined} onClick={() => onSelect(i)} className="cursor-pointer hover:bg-accent">
                    {cells(e).map((c, j) => (
                      <TableCell key={j} className={cn("font-mono", c.className)}>
                        {c.text}
                      </TableCell>
                    ))}
                  </TableRow>
                ))}
              </TableBody>
            </Table>
            {error && <Empty tone="error">{error}</Empty>}
            {empty}
          </CardContent>
        </Card>
        <Card>
          <CardHeader>
            <CardTitle>{detailTitle}</CardTitle>
            <CardDescription className="ml-auto">{detailMeta}</CardDescription>
          </CardHeader>
          {detail}
        </Card>
      </div>
    </Page>
  );
}
