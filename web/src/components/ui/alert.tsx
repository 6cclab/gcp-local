import * as React from "react"
import { cva, type VariantProps } from "class-variance-authority"
import { cn } from "cn"

// The console's banner: one row on a tint of its tone, the icon first, the
// title in the tone's color, the description muted. info is the Terraform
// note on a resource.
const alertVariants = cva(
  "group/alert relative flex w-full items-center gap-2.5 rounded-[10px] inset-ring px-3.5 py-2.5 text-left text-sm/[1.45] [&>svg]:size-[15px] [&>svg]:flex-none",
  {
    variants: {
      variant: {
        default: "inset-ring-border bg-card text-card-foreground",
        info: "inset-ring-info/22 bg-info/10 text-info",
        destructive: "inset-ring-destructive/30 bg-destructive/10 text-destructive",
      },
    },
    defaultVariants: {
      variant: "default",
    },
  }
)

function Alert({
  className,
  variant,
  ...props
}: React.ComponentProps<"div"> & VariantProps<typeof alertVariants>) {
  return (
    <div
      data-slot="alert"
      role={variant === "destructive" ? "alert" : undefined}
      className={cn(alertVariants({ variant }), className)}
      {...props}
    />
  )
}

function AlertTitle({ className, ...props }: React.ComponentProps<"span">) {
  return <span data-slot="alert-title" className={cn("min-w-0 [&_.font-mono]:text-foreground [&_.font-mono:last-child]:text-muted-foreground", className)} {...props} />
}

function AlertDescription({ className, ...props }: React.ComponentProps<"span">) {
  return <span data-slot="alert-description" className={cn("text-muted-foreground", className)} {...props} />
}

function AlertAction({ className, ...props }: React.ComponentProps<"div">) {
  return <div data-slot="alert-action" className={cn("ml-auto flex items-center gap-2", className)} {...props} />
}

export { Alert, AlertTitle, AlertDescription, AlertAction }
