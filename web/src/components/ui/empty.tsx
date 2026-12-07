import { cva, type VariantProps } from "class-variance-authority"
import { cn } from "cn"

// The console's empty state is a line of muted text inside its panel, not a
// centered illustration: "No messages waiting." The error tone shows why a
// load failed, wrapped so a long message stays readable.
const emptyVariants = cva("flex w-full min-w-0 flex-col gap-2 p-4 text-left text-sm", {
  variants: {
    tone: {
      default: "text-muted-foreground",
      error: "whitespace-pre-wrap text-destructive [overflow-wrap:anywhere]",
    },
  },
  defaultVariants: { tone: "default" },
})

function Empty({
  className,
  tone,
  ...props
}: React.ComponentProps<"div"> & VariantProps<typeof emptyVariants>) {
  return (
    <div
      data-slot="empty"
      role={tone === "error" ? "alert" : undefined}
      className={cn(emptyVariants({ tone }), className)}
      {...props}
    />
  )
}

function EmptyHeader({ className, ...props }: React.ComponentProps<"div">) {
  return <div data-slot="empty-header" className={cn("flex flex-col gap-1", className)} {...props} />
}

function EmptyMedia({ className, ...props }: React.ComponentProps<"div">) {
  return <div data-slot="empty-icon" className={cn("flex text-faint [&_svg]:size-4", className)} {...props} />
}

function EmptyTitle({ className, ...props }: React.ComponentProps<"div">) {
  return <div data-slot="empty-title" className={cn("font-medium text-foreground", className)} {...props} />
}

function EmptyDescription({ className, ...props }: React.ComponentProps<"div">) {
  return <div data-slot="empty-description" className={cn("text-muted-foreground", className)} {...props} />
}

function EmptyContent({ className, ...props }: React.ComponentProps<"div">) {
  return <div data-slot="empty-content" className={cn("flex items-center gap-2", className)} {...props} />
}

export {
  Empty,
  EmptyHeader,
  EmptyTitle,
  EmptyDescription,
  EmptyContent,
  EmptyMedia,
}
