// Where you are in a tree (a bucket's folders, a collection's documents, a
// database's keys), each step a button back to it.

import { Fragment } from "react";
import { Breadcrumb, BreadcrumbItem, BreadcrumbLink, BreadcrumbList, BreadcrumbSeparator } from "@/components/ui/breadcrumb";

/** `root` is the top step; `segments` the steps below it. `onPick(n)` goes
 *  to the step with the first n segments (0 for the root). */
export function PathBreadcrumb({ root, segments, onPick, label = "Path" }: { root: string; segments: string[]; onPick: (n: number) => void; label?: string }) {
  const steps = [root, ...segments];
  return (
    <Breadcrumb aria-label={label}>
      <BreadcrumbList className="gap-1.5 font-mono text-sm leading-[normal] text-muted-foreground">
        {steps.map((s, i) => (
          <Fragment key={i}>
            {i > 0 && <BreadcrumbSeparator className="text-faint">/</BreadcrumbSeparator>}
            <BreadcrumbItem>
              <BreadcrumbLink render={<button type="button" />} onClick={() => onPick(i)} aria-current={i === steps.length - 1 ? "location" : undefined}>
                {s}
              </BreadcrumbLink>
            </BreadcrumbItem>
          </Fragment>
        ))}
      </BreadcrumbList>
    </Breadcrumb>
  );
}
