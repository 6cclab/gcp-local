import * as React from "react"
import { cn } from "cn"

// The console's panel: a 12px-radius box with a hairline border. It has no
// padding of its own; a header is 48px with a rule under it, content brings
// its own padding (form) or none (tables, editors), and a footer sits at the
// bottom with a rule over it.
function Card({ className, ...props }: React.ComponentProps<"section">) {
  return (
    <section
      data-slot="card"
      className={cn(
        "group/card flex min-h-0 flex-col overflow-hidden rounded-xl bg-card text-card-foreground ring-1 ring-border ring-inset",
        className
      )}
      {...props}
    />
  )
}

function CardHeader({ className, ...props }: React.ComponentProps<"div">) {
  return (
    <div
      data-slot="card-header"
      className={cn(
        "flex h-12 flex-none items-center gap-2.5 border-b px-4",
        className
      )}
      {...props}
    />
  )
}

function CardTitle({ className, ...props }: React.ComponentProps<"h2">) {
  return (
    <h2
      data-slot="card-title"
      className={cn("m-0 font-heading text-md font-semibold", className)}
      {...props}
    />
  )
}

/** The small mono note at the header's right: a schema name, a count. */
function CardDescription({ className, ...props }: React.ComponentProps<"span">) {
  return (
    <span
      data-slot="card-description"
      className={cn("font-mono text-xs text-faint", className)}
      {...props}
    />
  )
}

/** The header's tools, pushed to the right. */
function CardAction({ className, ...props }: React.ComponentProps<"div">) {
  return (
    <div
      data-slot="card-action"
      className={cn("ml-auto flex items-center gap-2.5", className)}
      {...props}
    />
  )
}

function CardContent({ className, ...props }: React.ComponentProps<"div">) {
  return (
    <div
      data-slot="card-content"
      className={cn("flex min-h-0 flex-1 flex-col overflow-auto", className)}
      {...props}
    />
  )
}

function CardFooter({ className, ...props }: React.ComponentProps<"div">) {
  return (
    <div
      data-slot="card-footer"
      className={cn(
        "mt-auto flex flex-none items-center gap-2 border-t px-4 py-3",
        className
      )}
      {...props}
    />
  )
}

export {
  Card,
  CardHeader,
  CardFooter,
  CardTitle,
  CardAction,
  CardDescription,
  CardContent,
}
