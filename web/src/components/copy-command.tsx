// A command to run in a terminal, with a button that copies it.

import { CopyIcon } from "lucide-react";
import { Button } from "@/components/ui/button";
import { cn } from "@/lib/utils";
import { notify } from "@/ui";

export function CopyCommand({ text, className }: { text: string; className?: string }) {
  const copy = () =>
    navigator.clipboard.writeText(text).then(
      () => notify(`Copied ${text}.`),
      (e) => notify(`Couldn't copy: ${(e as Error).message}`, true),
    );
  return (
    <span data-slot="copy-command" className={cn("mt-2 flex h-8 items-center gap-2 rounded-[7px] bg-background pr-1 pl-2.5 font-mono text-sm text-foreground ring-1 ring-border ring-inset", className)}>
      <span className="text-faint">$</span>
      {text}
      <Button variant="secondary" size="icon-sm" className="ml-auto rounded-[5px] hover:bg-secondary hover:[&_svg]:text-foreground [&_svg]:size-[13px]" onClick={copy} title="Copy" aria-label={`Copy ${text}`}>
        <CopyIcon />
      </Button>
    </span>
  );
}
