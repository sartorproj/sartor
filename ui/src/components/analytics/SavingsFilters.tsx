import { useState, type ReactNode } from 'react';
import { Search } from 'lucide-react';
import { cn } from '@/lib/utils';
import { formatCount, pluralCount } from '@/lib/format';
import { AUTOSCALER_FILTERS, WORKLOAD_DIRECTIONS, type AutoscalerFilter, type WorkloadDirection } from '@/lib/api';
import { activeFilterCount, isFilterableValue, toggleValue } from '@/lib/workloadQuery';
import type { FacetValue } from '@/lib/workloadFacets';
import { DIRECTION_LABELS } from '@/lib/workloadDisplay';
import { FilterBar } from '../FilterBar';
import { Skeleton } from '../ops';
import { MultiSelect } from '../overview/MultiSelect';
import { SearchField } from '../SearchField';
import type { WorkloadExplorer } from './useWorkloadExplorer';

const AUTOSCALER_LABELS: Record<AutoscalerFilter, string> = { HPA: 'HPA', KEDA: 'KEDA', VPA: 'VPA', none: 'No autoscaler' };
const AUTOSCALER_TEXT: Record<AutoscalerFilter, string> = { HPA: 'text-hpa', KEDA: 'text-keda', VPA: 'text-vpa', none: 'text-muted-foreground' };

/** How many values a facet lists before "Show all". */
const COLLAPSED_VALUES = 8;

function Group({ title, children }: { title: string; children: ReactNode }) {
  return (
    <fieldset className="min-w-0">
      <legend className="mb-1 text-xs font-medium text-muted-foreground">{title}</legend>
      {children}
    </fieldset>
  );
}

function FacetRow({
  label,
  count,
  checked,
  onToggle,
  loading,
  title,
  labelClassName,
  marker,
  disabled,
}: {
  disabled?: boolean;
  label: ReactNode;
  count?: number;
  checked: boolean;
  onToggle: () => void;
  loading?: boolean;
  title?: string;
  labelClassName?: string;
  marker?: ReactNode;
}) {
  return (
    <label
      title={title}
      className={cn(
        'flex items-center gap-2 rounded px-1.5 py-1 text-13',
        disabled ? 'cursor-not-allowed opacity-50' : 'cursor-pointer hover:bg-accent/60',
        checked && 'bg-accent/40',
      )}
    >
      <input type="checkbox" className="peer sr-only" checked={checked} disabled={disabled} onChange={onToggle} />
      <span
        aria-hidden
        className={cn(
          'grid h-3.5 w-3.5 shrink-0 place-items-center rounded-[3px] border peer-focus-visible:ring-2 peer-focus-visible:ring-ring',
          checked ? 'border-primary bg-primary text-primary-foreground' : 'border-input',
        )}
      >
        {checked && (
          <svg viewBox="0 0 12 12" className="h-2.5 w-2.5" fill="none" stroke="currentColor" strokeWidth="2">
            <path d="M2.5 6.5 5 9l4.5-6" />
          </svg>
        )}
      </span>
      {marker}
      <span className={cn('min-w-0 flex-1 truncate', checked ? 'text-foreground' : 'text-muted-foreground', labelClassName)}>{label}</span>
      {loading ? (
        <Skeleton className="h-3 w-6" />
      ) : (
        count !== undefined && <span className="shrink-0 font-mono text-xs tabular-nums text-muted-foreground">{formatCount(count)}</span>
      )}
    </label>
  );
}

function ValueFacet({
  values,
  selected,
  onToggle,
  loading,
  emptyLabel,
  noun,
  facet,
}: {
  facet: 'namespace' | 'kind';
  values: FacetValue[] | undefined;
  selected: string[];
  onToggle: (value: string) => void;
  loading?: boolean;
  emptyLabel: string;
  noun: string;
}) {
  const [expanded, setExpanded] = useState(false);
  const [query, setQuery] = useState('');
  const known = values ?? selected.map((value) => ({ value, count: undefined as number | undefined }));
  if (loading && known.length === 0) {
    return (
      <div className="space-y-1.5 py-1" aria-label={`Loading ${noun}`}>
        <Skeleton className="h-4" />
        <Skeleton className="h-4 w-3/4" />
        <Skeleton className="h-4 w-5/6" />
      </div>
    );
  }
  if (known.length === 0) return <p className="px-1.5 py-1 text-xs text-muted-foreground">None</p>;
  const q = query.trim().toLowerCase();
  const matching = q ? known.filter((v) => (v.value || emptyLabel).toLowerCase().includes(q)) : known;
  const shown = expanded || q ? matching : matching.slice(0, COLLAPSED_VALUES);
  const hidden = matching.length - shown.length;
  return (
    <>
      {known.length > COLLAPSED_VALUES * 1.5 && (
        <div className="relative mb-1">
          <Search className="pointer-events-none absolute left-2 top-1/2 h-3 w-3 -translate-y-1/2 text-muted-foreground" />
          <input
            type="search"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            placeholder={`Filter ${noun}`}
            aria-label={`Filter ${noun}`}
            className="h-7 w-full rounded border border-border bg-muted pl-6 pr-2 text-xs placeholder:text-muted-foreground focus:outline-none focus:ring-1 focus:ring-ring"
          />
        </div>
      )}
      {shown.map((v) => {
        const filterable = isFilterableValue(facet, v.value);
        return (
        <FacetRow
          key={v.value}
          label={v.value || emptyLabel}
          title={filterable ? v.value : `${v.value || emptyLabel} (cannot be filtered on)`}
          disabled={!filterable && !selected.includes(v.value)}
          labelClassName={cn('font-mono text-xs', !v.value && 'italic')}
          count={v.count}
          loading={loading && v.count === undefined}
          checked={selected.includes(v.value)}
          onToggle={() => onToggle(v.value)}
        />
        );
      })}
      {q && matching.length === 0 && <p className="px-1.5 py-1 text-xs text-muted-foreground">No {noun} match</p>}
      {(hidden > 0 || (expanded && !q && known.length > COLLAPSED_VALUES)) && (
        <button type="button" className="px-1.5 pt-1 text-xs text-primary hover:underline" onClick={() => setExpanded((e) => !e)}>
          {hidden > 0 ? `Show ${formatCount(hidden)} more` : 'Show fewer'}
        </button>
      )}
    </>
  );
}

/** The filters of the savings with how many workloads each value has. They apply to the parts of the page that say so. */
export function SavingsFilters({ explorer }: { explorer: WorkloadExplorer }) {
  const { state: filters, updateFilters: onChange, scan, report } = explorer;
  const facets = explorer.derived?.facets;
  const loading = scan.isLoading;
  const active = activeFilterCount({ ...filters, clusters: [] });
  const more = filters.kinds.length + filters.autoscalers.length + [filters.conflicts, filters.included, filters.convertible].filter((v) => v !== undefined).length;
  const countOf = <T extends string>(list: FacetValue<T>[] | undefined, value: T) => list?.find((v) => v.value === value)?.count ?? (list ? 0 : undefined);
  const withCount = (label: string, count: number | undefined) => (count === undefined ? label : `${label} (${formatCount(count)})`);
  const flag = (key: 'conflicts' | 'included' | 'convertible', value: boolean) => onChange({ [key]: filters[key] === value ? undefined : value });
  const choice = (key: 'conflicts' | 'included' | 'convertible', value: boolean, label: string, count?: number, title?: string) => (
    <FacetRow label={label} title={title} count={count} loading={loading} checked={filters[key] === value} onToggle={() => flag(key, value)} />
  );
  const namespaces = [...new Set([...(facets?.namespaces.map((n) => n.value) ?? []), ...filters.namespaces])].filter((n) => isFilterableValue('namespace', n));
  return (
    <FilterBar
      moreActive={more}
      onClear={active > 0 ? explorer.resetFilters : undefined}
      result={active > 0 && report ? pluralCount(report.total, 'workload') : undefined}
      more={
        <div className="grid max-h-[60vh] gap-4 overflow-y-auto">
          {explorer.scanError && <p className="text-xs text-warn">There are no counts: {explorer.scanError}</p>}
          {scan.data?.truncated && <p className="text-xs text-muted-foreground">There are too many workloads to count all.</p>}
          <Group title="In the totals">
            {choice('included', true, 'Included', facets?.included.yes)}
            {choice('included', false, 'Left out', facets?.included.no, 'Workloads without an analysis, replica count or current request')}
          </Group>
          <Group title="Autoscaler">
            {AUTOSCALER_FILTERS.map((k) => (
              <FacetRow
                key={k}
                label={AUTOSCALER_LABELS[k]}
                labelClassName={cn('font-medium', AUTOSCALER_TEXT[k])}
                count={countOf(facets?.autoscalers, k)}
                loading={loading}
                checked={filters.autoscalers.includes(k)}
                onToggle={() => onChange({ autoscalers: toggleValue(filters.autoscalers, k) })}
              />
            ))}
            {choice('conflicts', true, 'Has conflicts', facets?.conflicts.yes)}
            {choice('conflicts', false, 'No conflicts', facets?.conflicts.no)}
            {(filters.convertible !== undefined || !!facets?.convertible.yes) &&
              choice('convertible', true, 'Target can be converted', facets?.convertible.yes, 'A percentage target could become a fixed value, which allows lower requests')}
            {filters.convertible === false && choice('convertible', false, 'Target can’t be converted')}
          </Group>
          <Group title="Workload kind">
            <ValueFacet values={facets?.kinds} selected={filters.kinds} loading={loading} emptyLabel="(unknown)" noun="kinds" facet="kind" onToggle={(v) => onChange({ kinds: toggleValue(filters.kinds, v) })} />
          </Group>
        </div>
      }
    >
      <SearchField label="Search workloads" value={filters.search} onChange={explorer.onSearch} />
      <MultiSelect noun="namespaces" options={namespaces} selected={filters.namespaces} labelOf={(n) => withCount(n, countOf(facets?.namespaces, n))} onChange={(selected) => onChange({ namespaces: selected })} />
      <MultiSelect
        noun="directions"
        options={[...WORKLOAD_DIRECTIONS]}
        selected={filters.directions}
        nameOf={(d) => DIRECTION_LABELS[d as WorkloadDirection]}
        labelOf={(d) => withCount(DIRECTION_LABELS[d as WorkloadDirection], countOf(facets?.directions, d as WorkloadDirection))}
        onChange={(selected) => onChange({ directions: selected as WorkloadDirection[] })}
      />
    </FilterBar>
  );
}
