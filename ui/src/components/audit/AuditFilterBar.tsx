import { useState } from 'react';
import { X } from 'lucide-react';
import { actionChoices, fromLocal, localTime, RANGES, resultChoices, typeChoices, type FilterName } from '@/lib/audit';
import type { AuditFilters } from '@/lib/v2/api';
import { CompactSelect } from '../detail/primitives';
import { Button } from '../ui/button';
import { Input } from '../ui/input';

export type SetFilters = (patch: Partial<Record<FilterName, string>>) => void;

/** Applied with Enter, or when the field is left. */
function TypedFilter({ label, placeholder, value, type = 'text', onChange }: { label: string; placeholder?: string; value: string; type?: 'text' | 'datetime-local'; onChange: (value: string) => void }) {
  const [typed, setTyped] = useState(value);
  // Follows the address, for example when all filters are cleared, and keeps the focus.
  const [applied, setApplied] = useState(value);
  if (value !== applied) {
    setApplied(value);
    setTyped(value);
  }
  const apply = () => typed.trim() !== value && onChange(typed.trim());
  return (
    <Input
      aria-label={label}
      title={label}
      type={type}
      maxLength={253}
      placeholder={placeholder}
      value={typed}
      onChange={(e) => setTyped(e.target.value)}
      onBlur={apply}
      // Without a form, because Enter in a field for a time doesn't send one.
      onKeyDown={(e) => e.key === 'Enter' && apply()}
      autoComplete="off"
      spellCheck={false}
      className={type === 'text' ? 'h-7 w-44' : 'h-7 w-48'}
    />
  );
}

export function AuditFilterBar({ filters: f, range, set }: { filters: AuditFilters; range: string; set: SetFilters }) {
  const text = (label: string, name: FilterName, value: string | undefined) => (
    <TypedFilter label={label} placeholder={label} value={value ?? ''} onChange={(v) => set({ [name]: v })} />
  );
  const [action, result, type] = [f.action ?? '', f.result?.[0] ?? '', f.objectType?.[0] ?? ''];
  const filtered = !!range || !!action || !!result || !!type || !!f.object || !!f.actor || !!f.namespace || !!f.operationId;
  return (
    <div role="group" aria-label="Filters" className="flex flex-wrap items-center gap-x-3 gap-y-2">
      <CompactSelect label="Time" value={range} options={RANGES} onChange={(v) => set({ range: v, ...(v === 'custom' ? {} : { from: '', to: '' }) })} />
      {range === 'custom' && (
        <>
          <TypedFilter label="From" type="datetime-local" value={localTime(f.from)} onChange={(v) => set({ range: 'custom', from: fromLocal(v) })} />
          <span className="text-xs text-muted-foreground">to</span>
          <TypedFilter label="To, not included" type="datetime-local" value={localTime(f.to)} onChange={(v) => set({ range: 'custom', to: fromLocal(v) })} />
        </>
      )}
      <CompactSelect label="What" value={action} options={actionChoices(action)} onChange={(v) => set({ action: v })} />
      <CompactSelect label="About" value={type} options={typeChoices(type)} onChange={(v) => set({ objectType: v })} />
      <CompactSelect label="Result" value={result} options={resultChoices(result)} onChange={(v) => set({ result: v })} />
      {text('By whom: name or id', 'actor', f.actor)}
      {text('About: name or id', 'object', f.object)}
      {text('Namespace', 'namespace', f.namespace?.[0])}
      {f.operationId && (
        <Button variant="secondary" size="sm" className="max-w-[16rem]" title={f.operationId} aria-label="Stop showing only one operation" onClick={() => set({ operationId: '' })}>
          <span className="truncate">Operation {f.operationId}</span> <X />
        </Button>
      )}
      {filtered && (
        <Button variant="ghost" size="sm" onClick={() => set({ range: '', from: '', to: '', action: '', result: '', objectType: '', object: '', actor: '', namespace: '', operationId: '' })}>
          Clear filters
        </Button>
      )}
    </div>
  );
}
