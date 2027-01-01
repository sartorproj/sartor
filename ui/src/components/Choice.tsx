import { useId } from 'react';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from './ui/select';

export interface ChoiceOption {
  /** Empty for the one that leaves everything in. */
  value: string;
  label: string;
}

/** One filter of a list. In the filter bar its options say what it is about; `labelled` is for behind "More filters". */
export function Choice({ label, value, options, onChange, labelled = false }: { label: string; value: string; options: readonly ChoiceOption[]; onChange: (value: string) => void; labelled?: boolean }) {
  const id = useId();
  const select = (
    // Radix doesn't allow an empty value.
    <Select value={value || 'all'} onValueChange={(v) => onChange(v === 'all' ? '' : v)}>
      <SelectTrigger id={id} aria-label={label} className={labelled ? undefined : 'w-auto min-w-28 max-w-full gap-2'}>
        <SelectValue />
      </SelectTrigger>
      <SelectContent>
        {options.map((o) => (
          <SelectItem key={o.value} value={o.value || 'all'}>
            {o.label}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  );
  if (!labelled) return select;
  return (
    <div className="grid gap-1">
      <label htmlFor={id} className="text-13 font-medium">
        {label}
      </label>
      {select}
    </div>
  );
}
