// design-studio: local-stack / Console {"screen":"resources-empty"}
// design-studio: local-stack / Console {"screen":"aws-unmanaged"}
// design-studio: local-stack / Console {"screen":"aws-resources-error"}
// A centred state for a list or a page with nothing to show: a line drawing,
// a title, one line, and what to do next (a command to copy, a button).

import { TriangleAlertIcon, UnplugIcon, type LucideIcon } from "lucide-react";
import type { ReactNode } from "react";
import { cn } from "@/lib/utils";

export function EmptyState({ art, title, children, mono, actions, className }: {
  art: ReactNode;
  title: ReactNode;
  /** The one line under the title. */
  children?: ReactNode;
  /** Set the line in the mono face (an error message, a path). */
  mono?: boolean;
  /** A CopyCommand on top, then buttons; stacked as one column. */
  actions?: ReactNode;
  className?: string;
}) {
  return (
    <div className={cn("flex min-h-0 flex-1 flex-col items-center justify-center gap-4 px-6 py-8 text-center", className)}>
      {art}
      <div className="flex flex-col items-center gap-1.5">
        <h3 className="m-0 text-md/[normal] font-medium text-foreground">{title}</h3>
        {children && <p className={cn("m-0 max-w-[440px] text-pretty text-muted-foreground", mono && "font-mono text-sm")}>{children}</p>}
      </div>
      {actions && <div className="flex flex-col items-stretch gap-3 has-[[data-slot=copy-command]]:min-w-[320px] [&_[data-slot=copy-command]]:mt-0">{actions}</div>}
    </div>
  );
}

// The drawings: 1.25px hairlines in the faint ink, panel and raised fills, no accent.
const line = "stroke-faint";

/** Three stacked cards with the service's icon on the front one; a warning badge when it failed. */
export function StackArt({ icon: Icon, error }: { icon: LucideIcon; error?: boolean }) {
  return (
    <span className="relative block h-[72px] w-24 flex-none" aria-hidden>
      <svg width="96" height="72" fill="none" strokeWidth="1.25" className="block">
        <rect className={cn(line, "fill-card")} x="30.5" y="11.5" width="50" height="34" rx="7" />
        <rect className={cn(line, "fill-card")} x="23.5" y="19.5" width="50" height="34" rx="7" />
        <rect className={cn(line, "fill-secondary")} x="16.5" y="27.5" width="50" height="34" rx="7" />
      </svg>
      <Icon className="absolute top-[44.5px] left-[41.5px] size-[18px] -translate-x-1/2 -translate-y-1/2 text-muted-foreground" />
      {error && (
        <span className="absolute top-12 left-[55px] flex size-6 items-center justify-center rounded-full bg-card text-destructive ring-[1.25px] ring-faint ring-inset">
          <TriangleAlertIcon className="size-3" />
        </span>
      )}
    </span>
  );
}

/** A dashed card with an unplugged plug: something the console has no pages for. */
export function UnpluggedArt() {
  return (
    <span className="relative block h-[72px] w-24 flex-none" aria-hidden>
      <svg width="96" height="72" fill="none" strokeWidth="1.25" className="block">
        <rect className={cn(line, "fill-card")} x="20.5" y="14.5" width="56" height="44" rx="8" strokeDasharray="4 3" />
      </svg>
      <UnplugIcon className="absolute top-[36.5px] left-[48.5px] size-[22px] -translate-x-1/2 -translate-y-1/2 text-muted-foreground" />
    </span>
  );
}

/** A file with a folded corner: zipped (no preview) or lines of text (too large). */
export function FileArt({ kind }: { kind: "archive" | "text" }) {
  return (
    <span className="block h-[72px] w-[61px] flex-none" aria-hidden>
      <svg width="61" height="72" fill="none" strokeWidth="1.25" strokeLinecap="round" strokeLinejoin="round" className="block">
        <path className={cn(line, "fill-secondary")} d="M14.5 6.5h22l14 14v43a4 4 0 0 1-4 4h-32a4 4 0 0 1-4-4v-53a4 4 0 0 1 4-4z" />
        <path className={line} d="M36.5 6.5v10a4 4 0 0 0 4 4h10" />
        {kind === "archive" ? (
          <>
            <path className={line} d="M30.5 12.5v24" strokeDasharray="3 3" />
            <rect className={cn(line, "fill-secondary")} x="27.5" y="38.5" width="6" height="9" rx="2" />
          </>
        ) : (
          <path className={line} d="M19.5 34.5h22M19.5 42.5h22M19.5 50.5h14" />
        )}
      </svg>
    </span>
  );
}
