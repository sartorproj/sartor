import { useEffect, useRef, useState } from 'react';
import { Search } from 'lucide-react';
import { MAX_SEARCH_LENGTH } from '@/lib/workloadQuery';
import { cn } from '@/lib/utils';
import { Input } from './ui/input';

/** Browsers limit how often a page may change its address. */
const WAIT_MS = 250;

/** A search whose text is in the address, which follows a moment after the last key. */
export function SearchField({ label, value, onChange, className }: { label: string; value: string; onChange: (value: string) => void; className?: string }) {
  const [draft, setDraft] = useState<{ text: string; of: string }>();
  const timer = useRef<ReturnType<typeof setTimeout>>(undefined);
  useEffect(() => () => clearTimeout(timer.current), []);
  // Another filter can change while this one waits.
  const latest = useRef(onChange);
  useEffect(() => {
    latest.current = onChange;
  }, [onChange]);
  // Another value in the address, as after "Clear filters" or Back, replaces what was typed.
  const text = draft && draft.of === value ? draft.text : value;
  const change = (next: string) => {
    setDraft({ text: next, of: value });
    clearTimeout(timer.current);
    timer.current = setTimeout(() => {
      if (next.trim() !== value) latest.current(next.trim());
    }, WAIT_MS);
  };
  return (
    <div className={cn('relative w-full sm:w-64', className)}>
      <Search aria-hidden className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground" />
      <Input type="search" aria-label={label} placeholder={label} value={text} maxLength={MAX_SEARCH_LENGTH} onChange={(e) => change(e.target.value)} className="pl-8" />
    </div>
  );
}
