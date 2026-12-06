// One choice out of a few, as a row of toggle buttons: a time range, a
// filter, an option in a form. Arrow keys move between them. For a switch
// that changes what the page shows, use Tabs.

import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { ToggleGroup, ToggleGroupItem } from "@/components/ui/toggle-group";
import { cn } from "@/lib/utils";

export function Segmented<T extends string>({ label, options, value, onChange, full, className }: {
  /** What the choice is about, for screen readers: "Time range". */
  label: string;
  options: [T, string][];
  value: T;
  onChange: (v: T) => void;
  /** Stretch to the row's width, the options sharing it evenly. */
  full?: boolean;
  className?: string;
}) {
  return (
    <ToggleGroup
      aria-label={label}
      variant="segment"
      size="segment"
      value={[value]}
      // Clicking the chosen option again would leave none chosen; it stays.
      onValueChange={(v: string[]) => { if (v[0] !== undefined && v[0] !== value) onChange(v[0] as T); }}
      className={cn(full && "w-full", className)}
    >
      {options.map(([v, text]) => (
        <ToggleGroupItem key={v} value={v} className={cn(full && "flex-1")}>
          {text}
        </ToggleGroupItem>
      ))}
    </ToggleGroup>
  );
}

/** Tabs in the same look: a switch between views of the page (a resource's
 *  Fields, JSON and Activity; a service's resource types). */
export function SegmentTabs<T extends string>({ label, options, value, onChange }: { label: string; options: [T, string][]; value: T; onChange: (v: T) => void }) {
  return (
    <Tabs value={value} onValueChange={(v: T) => onChange(v)}>
      <TabsList aria-label={label}>
        {options.map(([v, text]) => (
          <TabsTrigger key={v} value={v}>
            {text}
          </TabsTrigger>
        ))}
      </TabsList>
    </Tabs>
  );
}
