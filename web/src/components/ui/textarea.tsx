import * as React from "react"
import { cn } from "cn"

// Free text in the console's mono face (secret values, stream records).
// JSON and SQL go in the code editors instead.
function Textarea({ className, ...props }: React.ComponentProps<"textarea">) {
  return (
    <textarea
      data-slot="textarea"
      spellCheck={false}
      className={cn(
        "flex min-h-[132px] w-full resize-y rounded-lg border border-input bg-background px-3 py-2.5 font-mono text-[12.5px] leading-[22px] whitespace-pre text-foreground transition-colors outline-none placeholder:text-faint focus-visible:border-ring focus-visible:ring-3 focus-visible:ring-ring/25 disabled:cursor-not-allowed disabled:opacity-50 aria-invalid:border-destructive aria-invalid:ring-3 aria-invalid:ring-destructive/30",
        className
      )}
      {...props}
    />
  )
}

export { Textarea }
