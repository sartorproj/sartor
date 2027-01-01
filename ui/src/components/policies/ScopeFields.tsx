import { Plus, X } from 'lucide-react';
import { SELECTOR_KEYS, selectorDraft, type SelectorDraft, type SelectorKey } from '@/lib/policies';
import { TextField } from '../FormField';
import { Button } from '../ui/button';

const MAX_ROWS = 50;

const LABELS: Record<SelectorKey, { label: string; example: string }> = {
  clusters: { label: 'Clusters', example: 'production-*' },
  namespaces: { label: 'Namespaces', example: 'shop, team-*' },
  kinds: { label: 'Kinds', example: 'Deployment' },
  names: { label: 'Names', example: '*-worker' },
};

function Rows({ title, none, noun, rows, onChange, error }: { title: string; none: string; noun: string; rows: SelectorDraft[]; onChange: (rows: SelectorDraft[]) => void; error?: string }) {
  return (
    <fieldset className="min-w-0 space-y-3">
      <legend className="font-medium">{title}</legend>
      {rows.length === 0 && <p className="text-xs text-muted-foreground">{none}</p>}
      {rows.map((row, i) => (
        <div key={row.id} role="group" aria-label={`${noun} ${i + 1}`} className="flex items-start gap-2 rounded-md border border-border p-3">
          <div className="grid min-w-0 flex-1 grid-cols-1 gap-3 sm:grid-cols-2 xl:grid-cols-4">
            {SELECTOR_KEYS.map((key) => (
              <TextField key={key} label={LABELS[key].label} value={row[key]} onChange={(text) => onChange(rows.map((r) => (r.id === row.id ? { ...r, [key]: text } : r)))} placeholder={`All, or ${LABELS[key].example}`} />
            ))}
          </div>
          <Button type="button" variant="ghost" size="icon" className="shrink-0" aria-label={`Remove ${noun} ${i + 1}`} onClick={() => onChange(rows.filter((r) => r.id !== row.id))}>
            <X />
          </Button>
        </div>
      ))}
      {error && (
        <p role="alert" className="text-xs text-bad [overflow-wrap:anywhere]">
          {error}
        </p>
      )}
      <Button type="button" variant="outline" size="sm" disabled={rows.length >= MAX_ROWS} onClick={() => onChange([...rows, selectorDraft()])}>
        <Plus /> Add {noun}
      </Button>
    </fieldset>
  );
}

/** Which workloads a policy is for. */
export function ScopeFields(props: { include: SelectorDraft[]; exclude: SelectorDraft[]; onInclude: (rows: SelectorDraft[]) => void; onExclude: (rows: SelectorDraft[]) => void; includeError?: string; excludeError?: string }) {
  return (
    <div className="space-y-5">
      <p className="text-xs text-muted-foreground">
        A workload matches a row when it matches all of its fields. Separate several names with commas; <code className="font-mono text-foreground">*</code> stands for any characters.
      </p>
      <Rows title="Applies to workloads that match any of these" none="Nothing is listed, so it applies to every workload." noun="row" rows={props.include} onChange={props.onInclude} error={props.includeError} />
      <Rows title="Except those that match any of these" none="No exceptions." noun="exception" rows={props.exclude} onChange={props.onExclude} error={props.excludeError} />
    </div>
  );
}
