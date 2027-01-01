import { useId } from 'react';
import { cn } from '@/lib/utils';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from './ui/select';

const ALL = '\0all';

/** One filter with one value. In a `FilterBar` it says what it is by its text for "all", and behind "More filters" it has a label. */
export function FilterSelect({ label, all, value, options, onChange, labelled = false }: { label: string; all: string; value: string | undefined; options: ReadonlyArray<{ value: string; label: string }>; onChange: (value: string | undefined) => void; labelled?: boolean }) {
  const id = useId();
  return (
    <div className={cn(labelled && 'grid gap-1')}>
      {labelled && (
        <span id={id} className="text-xs text-muted-foreground">
          {label}
        </span>
      )}
      <Select value={value ?? ALL} onValueChange={(v) => onChange(v === ALL ? undefined : v)}>
        <SelectTrigger aria-label={labelled ? undefined : label} aria-labelledby={labelled ? id : undefined} className={cn('[&>span]:truncate', labelled ? 'w-full' : 'w-auto max-w-56 gap-1.5')}>
          <SelectValue />
        </SelectTrigger>
        <SelectContent>
          <SelectItem value={ALL}>{all}</SelectItem>
          {options.map((o) => (
            <SelectItem key={o.value} value={o.value}>
              {o.label}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
    </div>
  );
}
