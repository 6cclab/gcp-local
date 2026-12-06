import { CloudIcon } from "lucide-react";
import { cn } from "@/lib/utils";
import type { Cloud } from "@/lib/cloud";

export function CloudTile({ cloud, size = "default", dim }: { cloud: Cloud; size?: "default" | "sm"; dim?: boolean }) {
  return (
    <span className={cn(
      "flex flex-none items-center justify-center",
      size === "sm" ? "size-5 rounded-[5px]" : "size-6 rounded-[7px]",
      cloud === "gcp" ? "bg-gcp/20 text-[#93b7ff]" : "bg-aws/18 text-[#f4b860]",
      dim && "opacity-50",
    )}>
      <CloudIcon className="size-[13px]! text-inherit!" />
    </span>
  );
}
