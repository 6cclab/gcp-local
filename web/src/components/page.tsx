// A page in the console's main area, and its header.

import type { ReactNode } from "react";
import { cn } from "@/lib/utils";

/** The main area beside the rail: 20px in, its parts 16px apart. It
 *  scrolls; panels in it scroll on their own. */
export function Page({ children, className }: { children: ReactNode; className?: string }) {
  return <main className={cn("col-start-2 row-start-2 flex min-h-0 flex-col gap-4 overflow-auto p-5", className)}>{children}</main>;
}

/** The top of a page: where it sits (crumb), its title, a line under it,
 *  and its actions on the right. */
export function PageHeader({ crumb, title, mono, description, below, actions, className }: {
  /** Where the page sits: "my-project / Pub/Sub / topics". */
  crumb?: ReactNode;
  title: ReactNode;
  /** The title is an ID (a resource's name), set in the mono face. */
  mono?: boolean;
  /** A line under the title. */
  description?: ReactNode;
  /** Something under the title in place of a line, such as a PathBreadcrumb. */
  below?: ReactNode;
  /** Buttons, tabs, a toggle group: right-aligned, at the title's baseline. */
  actions?: ReactNode;
  className?: string;
}) {
  return (
    <div className={cn("flex flex-none items-end gap-3", className)}>
      <div className="min-w-0">
        {crumb && <div className="mb-1.5 font-mono text-xs text-faint">{crumb}</div>}
        <h1 className={cn("m-0", mono ? "font-mono text-[24px] leading-[1.2] font-medium tracking-[-0.01em]" : "text-2xl leading-[1.15] font-semibold tracking-[-0.02em]")}>{title}</h1>
        {description && <p className="m-0 mt-1 text-muted-foreground">{description}</p>}
        {below && <div className="mt-1.5">{below}</div>}
      </div>
      {actions && <div className="ml-auto flex flex-none items-center gap-2">{actions}</div>}
    </div>
  );
}
