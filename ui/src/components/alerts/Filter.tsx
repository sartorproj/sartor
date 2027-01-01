import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';

const ALL = 'all';

/** One filter of a list; the empty value is for all. */
export function Filter({ label, all, value, options, onChange }: { label: string; all?: string; value: string; options: readonly { value: string; label: string }[]; onChange: (value: string) => void }) {
  const items = options.map((o) => ({ value: o.value || ALL, label: o.label }));
  return (
    <Select value={value || ALL} onValueChange={(v) => onChange(v === ALL ? '' : v)}>
      <SelectTrigger aria-label={label} className="w-auto min-w-36 gap-2 pointer-coarse:min-h-11">
        <SelectValue />
      </SelectTrigger>
      <SelectContent>
        {all && <SelectItem value={ALL}>{all}</SelectItem>}
        {items.map((o) => (
          <SelectItem key={o.value} value={o.value}>
            {o.label}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  );
}
