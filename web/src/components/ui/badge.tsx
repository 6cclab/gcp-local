import { mergeProps } from "@base-ui/react/merge-props"
import { useRender } from "@base-ui/react/use-render"
import { cva, type VariantProps } from "class-variance-authority"
import { cn } from "cn"

// The console's status chips: 11px mono on a 14% tint of the status color.
// outline is the plain chip (muted text, hairline border).
const badgeVariants = cva(
  "group/badge inline-flex w-fit shrink-0 items-center gap-1.5 overflow-hidden rounded-md border border-transparent px-2 font-mono text-xs whitespace-nowrap transition-colors focus-visible:border-ring focus-visible:ring-[3px] focus-visible:ring-ring/50 [&>svg]:pointer-events-none [&>svg]:size-3!",
  {
    variants: {
      variant: {
        default: "bg-primary text-primary-foreground [a]:hover:bg-primary/80",
        ok: "bg-ok/14 text-ok",
        info: "bg-info/14 text-info",
        warn: "bg-warn/14 text-warn",
        destructive: "bg-destructive/14 text-destructive",
        outline: "border-border text-muted-foreground [a]:hover:bg-accent [a]:hover:text-foreground",
      },
      size: {
        default: "h-[22px]",
        sm: "h-[18px]",
      },
    },
    defaultVariants: {
      variant: "outline",
      size: "default",
    },
  }
)

function Badge({
  className,
  variant = "outline",
  size = "default",
  dot,
  children,
  render,
  ...props
}: useRender.ComponentProps<"span"> & VariantProps<typeof badgeVariants> & { dot?: boolean }) {
  return useRender({
    defaultTagName: "span",
    props: mergeProps<"span">(
      {
        className: cn(badgeVariants({ variant, size }), className),
        children: (
          <>
            {dot && <span data-slot="badge-dot" className="size-1.5 rounded-full bg-current" />}
            {children}
          </>
        ),
      },
      props
    ),
    render,
    state: {
      slot: "badge",
      variant,
    },
  })
}

export { Badge, badgeVariants }
