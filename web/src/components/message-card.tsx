// One message in a list: a line of facts about it (ID, attributes, how often
// it was received), its body, and a checkbox when it can be picked.

import type { ReactNode } from "react";
import { cn } from "@/lib/utils";
import { RowCheckbox } from "./row-checkbox";

export function MessageCard({ meta, children, pick, className }: {
  /** The line above the body. Each child is spaced out; put flex-1 on a
   *  spacer to push the rest right. */
  meta: ReactNode;
  /** The body, as it was sent. */
  children: ReactNode;
  /** When the message can be picked: the whole card toggles it. */
  pick?: { checked: boolean; onToggle: () => void; label: string };
  className?: string;
}) {
  return (
    <div
      data-state={pick?.checked ? "selected" : undefined}
      onClick={pick?.onToggle}
      className={cn(
        "grid gap-3 border-b px-4 py-3",
        pick ? "cursor-pointer grid-cols-[14px_minmax(0,1fr)] data-[state=selected]:bg-primary/9" : "grid-cols-[minmax(0,1fr)]",
        className,
      )}
    >
      {pick && (
        <span className="mt-0.5">
          <RowCheckbox {...pick} />
        </span>
      )}
      <div className="min-w-0">
        <div className="flex items-center gap-2.5 font-mono text-xs text-faint">{meta}</div>
        <pre className="m-0 mt-1.5 font-mono text-sm leading-normal whitespace-pre-wrap text-foreground [overflow-wrap:anywhere]">{children}</pre>
      </div>
    </div>
  );
}
