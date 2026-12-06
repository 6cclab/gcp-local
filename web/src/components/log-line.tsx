// One log line: the time, then who wrote it (bold) and what it says.

import type { ReactNode } from "react";

export function LogLine({ time, source, children }: { time: ReactNode; source?: ReactNode; children: ReactNode }) {
  return (
    <div className="grid grid-cols-[62px_minmax(0,1fr)] gap-2.5 px-4 py-2 font-mono text-sm leading-normal text-muted-foreground">
      <span className="text-faint">{time}</span>
      <span className="truncate">
        {source && <b className="font-medium text-foreground">{source}</b>} {children}
      </span>
    </div>
  );
}
