// An HCL change, line by line: what Terraform has, and what keeps the
// console's edit. Removed lines are <del>, added ones <ins>.

import { cn } from "@/lib/utils";

export function HclDiff({ caption, lines, className }: { caption?: string; lines: { sign: string; text: string }[]; className?: string }) {
  return (
    <div className={cn("rounded-lg border bg-background px-3 py-2.5 font-mono text-sm leading-5", className)}>
      {caption && <div className="mb-1 text-xs text-faint">{caption}</div>}
      {lines.map((l, i) => {
        const text = (
          <>
            {l.sign === " " ? " " : l.sign}
            {l.text}
          </>
        );
        if (l.sign === "-") return <del key={i} className="block text-destructive no-underline">{text}</del>;
        if (l.sign === "+") return <ins key={i} className="block text-ok no-underline">{text}</ins>;
        return <div key={i}>{text}</div>;
      })}
    </div>
  );
}
