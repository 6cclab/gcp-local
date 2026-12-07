import * as React from "react"
import { Input as InputPrimitive } from "@base-ui/react/input"
import { cn } from "cn"

// The console's input: 32px on the page background, hairline border, the
// primary color and a soft ring on focus. A file input shows its button as
// a small raised chip.
function Input({ className, type, ...props }: React.ComponentProps<"input">) {
  return (
    <InputPrimitive
      type={type}
      data-slot="input"
      className={cn(
        "h-8 w-full min-w-0 rounded-lg border border-input bg-background px-[9px] text-base text-foreground transition-colors outline-none placeholder:text-faint focus-visible:border-ring focus-visible:ring-3 focus-visible:ring-ring/25 disabled:pointer-events-none disabled:cursor-not-allowed disabled:opacity-50 aria-invalid:border-destructive aria-invalid:ring-3 aria-invalid:ring-destructive/30",
        "file:mr-2 file:h-6 file:cursor-pointer file:rounded-md file:border-0 file:bg-secondary file:px-2 file:font-sans file:text-sm file:font-medium file:text-foreground",
        type === "file" && "cursor-pointer px-1 py-[3px] text-muted-foreground",
        className
      )}
      {...props}
    />
  )
}

export { Input }
