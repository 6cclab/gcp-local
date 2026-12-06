import { Checkbox } from "@/components/ui/checkbox";

/** A row's checkbox. Rows are often clickable too (to pick or to open
 *  them), so the checkbox's own click stops here instead of counting twice. */
export function RowCheckbox({ checked, onToggle, label }: { checked: boolean; onToggle: () => void; label: string }) {
  return <Checkbox checked={checked} onCheckedChange={() => onToggle()} onClick={(e) => e.stopPropagation()} aria-label={label} />;
}
