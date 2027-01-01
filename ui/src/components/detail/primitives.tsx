import { useId, type ReactNode } from 'react';
import { AlertTriangle, Info } from 'lucide-react';
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from '@/components/ui/select';
import type { ExplanationBasis } from '@/lib/api';
import { TONE_TEXT, type Tone } from '@/lib/format';
import { serverText } from '@/lib/serverText';
import { BASIS_LABELS, type SummaryWarning } from '@/lib/tailoringDetail';
import { cn } from '@/lib/utils';
import { Eyebrow } from '../ops';
import { AllOfIt } from '../ServerMessage';

/** A titled panel of the detail page: plain heading, optional description and header controls. */
export function Section({
  id,
  title,
  description,
  actions,
  children,
  className,
  bodyClassName,
}: {
  id?: string;
  title: ReactNode;
  description?: ReactNode;
  actions?: ReactNode;
  children: ReactNode;
  className?: string;
  bodyClassName?: string;
}) {
  const headingId = id ? `${id}-title` : undefined;
  return (
    <section id={id} aria-labelledby={headingId} className={cn('min-w-0 rounded-lg border border-border bg-card', className)}>
      <header className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2 border-b border-border px-5 py-3">
        <div className="min-w-0">
          <h2 id={headingId} className="text-sm font-semibold text-foreground">
            {title}
          </h2>
          {description && <p className="mt-0.5 text-xs text-muted-foreground">{description}</p>}
        </div>
        {actions && <div className="flex min-w-0 flex-wrap items-center gap-2">{actions}</div>}
      </header>
      <div className={cn('p-5', bodyClassName)}>{children}</div>
    </section>
  );
}

const METER_FILL: Record<Tone, string> = { good: 'bg-good', warn: 'bg-warn', bad: 'bg-bad', info: 'bg-info', neutral: 'bg-info' };

/** A score from 0 to 100 at the right of a section. */
export function ScoreMeter({ label, value, unit, note, tone = 'neutral' }: { label: string; value: number; unit: string; note?: ReactNode; tone?: Tone }) {
  const labelId = useId();
  return (
    <div className="shrink-0 border-border md:w-[210px] md:border-l md:pl-6">
      <Eyebrow id={labelId}>{label}</Eyebrow>
      <div className={cn('mt-1 font-mono text-2xl tabular-nums', tone === 'neutral' ? 'text-foreground' : TONE_TEXT[tone])}>
        {value}
        <span className={cn(unit !== '%' && 'ml-1.5 text-xs text-muted-foreground')}>{unit}</span>
      </div>
      <div role="meter" aria-labelledby={labelId} aria-valuemin={0} aria-valuemax={100} aria-valuenow={value} className="mt-2 h-1.5 overflow-hidden rounded-full bg-muted">
        <div className={cn('h-full rounded-full', METER_FILL[tone])} style={{ width: `${value}%` }} />
      </div>
      {note && <div className="mt-1.5 text-xs text-muted-foreground">{note}</div>}
    </div>
  );
}

export interface SegmentedOption<T extends string> {
  value: T;
  label: string;
}

/** A row of mutually exclusive buttons. */
export function Segmented<T extends string>({
  label,
  options,
  value,
  onChange,
}: {
  label: string;
  options: readonly SegmentedOption<T>[];
  value: T;
  onChange: (value: T) => void;
}) {
  return (
    <div role="group" aria-label={label} className="inline-flex shrink-0 overflow-hidden rounded-md border border-border text-xs">
      {options.map((o, i) => (
        <button
          key={o.value}
          type="button"
          aria-pressed={o.value === value}
          onClick={() => onChange(o.value)}
          className={cn(
            'whitespace-nowrap px-3 py-1 transition-colors',
            i > 0 && 'border-l border-border',
            o.value === value ? 'bg-accent text-foreground' : 'text-muted-foreground hover:text-foreground',
          )}
        >
          {o.label}
        </button>
      ))}
    </div>
  );
}

/** Radix Select reserves the empty string for "no value", so an unnamed option is stored under this key. */
const EMPTY_OPTION_VALUE = '\u0000empty';

/** A compact select, for lists that may be long (containers). */
export function CompactSelect({
  label,
  value,
  options,
  onChange,
}: {
  label: string;
  value: string;
  options: ReadonlyArray<string | SegmentedOption<string>>;
  onChange: (value: string) => void;
}) {
  const labelId = useId();
  const items = options.map((o) => (typeof o === 'string' ? { value: o, label: o || '(unnamed)' } : o));
  const selected = items.find((o) => o.value === value) ?? items[0];
  const encode = (v: string) => (v === '' ? EMPTY_OPTION_VALUE : v);
  return (
    <div className="flex min-w-0 items-center gap-1.5 text-xs text-muted-foreground">
      <span id={labelId} className="shrink-0">
        {label}
      </span>
      <Select value={encode(selected?.value ?? value)} onValueChange={(v) => onChange(v === EMPTY_OPTION_VALUE ? '' : v)}>
        <SelectTrigger
          aria-labelledby={labelId}
          className="h-7 w-auto min-w-0 max-w-[14rem] gap-1.5 border-border px-1.5 font-mono text-xs text-foreground [&>span]:truncate"
        >
          <SelectValue>{selected?.label}</SelectValue>
        </SelectTrigger>
        <SelectContent>
          {items.map((o) => (
            <SelectItem key={o.value} value={encode(o.value)} className="font-mono text-xs">
              {o.label}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
    </div>
  );
}

const BASIS_CLASSES: Record<ExplanationBasis, string> = {
  total: 'border-border bg-muted text-muted-foreground',
  averagePerPod: 'border-info/30 bg-info/10 text-info',
  busiestPod: 'border-busiest/30 bg-busiest/10 text-busiest',
  rule: 'border-good/30 bg-good/10 text-good',
};

/** Which pods a number comes from: Total, Average per pod, Busiest pod or Sartor rule. */
export function BasisTag({ basis }: { basis: ExplanationBasis }) {
  return (
    <span
      className={cn(
        'inline-flex shrink-0 items-center whitespace-nowrap rounded border px-1.5 py-0.5 text-xs font-semibold leading-3',
        BASIS_CLASSES[basis],
      )}
    >
      {BASIS_LABELS[basis]}
    </span>
  );
}

/** Before the detail of a warning with a title. */
const COLON = /^: /;

export function WarningList({ warnings, className }: { warnings: SummaryWarning[]; className?: string }) {
  if (warnings.length === 0) return null;
  return (
    <ul aria-label="Warnings" className={cn('flex flex-col gap-1 text-xs', className)}>
      {warnings.map((w) => {
        const detail = w.detail.replace(COLON, '');
        const { short, full } = w.raw ? serverText(detail) : { short: detail };
        return (
          <li key={w.key} className={cn('flex items-start gap-2', w.severe ? 'text-bad' : 'text-warn')}>
            <AlertTriangle aria-hidden className="mt-0.5 h-3.5 w-3.5 shrink-0" />
            <div className="min-w-0 [overflow-wrap:anywhere]">
              {w.title && <b className="font-semibold">{w.title}</b>}
              <span className="text-muted-foreground">{COLON.test(w.detail) && ': '}{short}</span>
              {full && <AllOfIt text={full} />}
            </div>
          </li>
        );
      })}
    </ul>
  );
}

/** A short note in place of a section's content, e.g. on an older server. */
export function InlineNote({ children, className }: { children: ReactNode; className?: string }) {
  return (
    <div role="status" className={cn('flex items-start gap-2 rounded-md border border-dashed border-border px-3 py-2.5 text-13 text-muted-foreground', className)}>
      <Info className="mt-0.5 h-3.5 w-3.5 shrink-0" />
      <div className="min-w-0 [overflow-wrap:anywhere]">{children}</div>
    </div>
  );
}

export function LegendItem({ color, label, kind = 'line' }: { color: string; label: string; kind?: 'line' | 'dash' | 'band' }) {
  return (
    <span className="inline-flex items-center gap-1.5">
      {kind === 'band' ? (
        <span aria-hidden className="h-2.5 w-3.5 rounded-sm" style={{ background: color, opacity: 0.25 }} />
      ) : (
        <span aria-hidden className="w-4" style={{ borderTop: `2px ${kind === 'dash' ? 'dashed' : 'solid'} ${color}` }} />
      )}
      {label}
    </span>
  );
}
