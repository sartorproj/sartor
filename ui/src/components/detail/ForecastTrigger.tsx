import { ExternalLink } from 'lucide-react';
import { forecastTriggerView, triggerPullRequest, type OpenPullRequest } from '@/lib/forecastTrigger';
import type { Schemas } from '@/lib/v2/client';
import { cn } from '@/lib/utils';
import { Pill } from '../ops';
import { WarningList } from './primitives';

/** Whether KEDA scales on the forecast, and what is missing for that. */
export function ForecastTrigger({ trigger, pullRequest }: { trigger: Schemas['ForecastTrigger']; pullRequest?: OpenPullRequest }) {
  const { label, tone, text, reason, facts, warning } = forecastTriggerView(trigger, pullRequest);
  const link = triggerPullRequest(trigger, pullRequest);
  return (
    <section aria-label="Scaling on the forecast" className="mb-4 rounded-md border border-border px-3.5 py-3">
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
        <h3 className="text-13 font-semibold">Scaling on the forecast</h3>
        <Pill tone={tone}>{label}</Pill>
        {link?.url && (
          <a href={link.url} target="_blank" rel="noopener noreferrer" className="inline-flex items-center gap-1 text-13 text-primary hover:underline">
            {link.label}
            <ExternalLink aria-hidden className="size-3.5" />
            <span className="sr-only"> (opens in a new tab)</span>
          </a>
        )}
      </div>
      {text && <p className="mt-1.5 text-13">{text}</p>}
      {reason && <p className="mt-1 text-13 text-muted-foreground [overflow-wrap:anywhere]">{reason}</p>}
      {facts.length > 0 && (
        <dl className="mt-3 flex flex-wrap gap-x-8 gap-y-2">
          {facts.map((f) => (
            <div key={f.label} className="min-w-0">
              <dt className="text-xs text-muted-foreground">{f.label}</dt>
              <dd className={cn('text-13 [overflow-wrap:anywhere]', f.mono && 'font-mono')}>
                {f.value} {f.note && <span className="text-xs text-muted-foreground">{f.note}</span>}
              </dd>
            </div>
          ))}
        </dl>
      )}
      <WarningList warnings={warning ? [warning] : []} className="mt-3 text-13" />
    </section>
  );
}
