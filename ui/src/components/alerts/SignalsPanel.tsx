import { useState } from 'react';
import { ExternalLink } from '@/components/ExternalLink';
import { Pill } from '@/components/ops';
import { Panel } from '@/components/Page';
import { Button } from '@/components/ui/button';
import { serviceName, severityView, stateView } from '@/lib/alerts';
import { formatCount, pluralCount } from '@/lib/format';
import type { Schemas } from '@/lib/v2/client';

const FIRST = 5;

function Signal({ signal: s, receiver, now, open }: { signal: Schemas['AlertSignal']; receiver: string; now: number; open: boolean }) {
  const severity = severityView(s.severity);
  const labels = Object.entries(s.labels);
  const state = stateView({ state: s.state, severity: s.severity, openedAt: s.startsAt ?? s.lastSeenAt, endedAt: s.endsAt, lastSeenAt: s.lastSeenAt }, now);
  return (
    <li className="border-t border-border px-4 py-3 [overflow-wrap:anywhere]">
      <div className="flex flex-wrap items-baseline gap-x-2 gap-y-1">
        <span className="font-medium">{s.title}</span>
        <Pill tone={severity.tone}>{severity.label}</Pill>
        <span className="text-13 text-muted-foreground">{s.startsAt || s.state !== 'firing' ? state.text : state.label}</span>
      </div>
      {s.description && <p className="mt-1 whitespace-pre-line">{s.description}</p>}
      {labels.length > 0 && (
        <details open={open} className="mt-1 text-13">
          <summary className="cursor-pointer text-muted-foreground hover:text-foreground pointer-coarse:py-2">{pluralCount(labels.length, 'label')}</summary>
          <dl className="mt-1 grid gap-x-4 gap-y-0.5 font-mono text-xs sm:grid-cols-[minmax(0,14rem)_minmax(0,1fr)]">
            {labels.map(([name, value]) => (
              <div key={name} className="contents">
                <dt className="text-muted-foreground">{name}</dt>
                <dd className="max-sm:pb-1">{value}</dd>
              </div>
            ))}
          </dl>
        </details>
      )}
      {s.sourceURL && <ExternalLink href={s.sourceURL} className="text-13">Open in {serviceName(receiver)}</ExternalLink>}
    </li>
  );
}

/** The alerts of the service that Sartor put together. Their texts come from there and are only shown as text. */
export function SignalsPanel({ alert, now }: { alert: Schemas['AlertDetail']; now: number }) {
  const [all, setAll] = useState(false);
  const { signals, signalCount, receiver, workload } = alert;
  if (signals.length === 0) return null;
  const shown = all ? signals : signals.slice(0, FIRST);
  return (
    <Panel title={`From ${serviceName(receiver)}`} note={pluralCount(signalCount, 'signal')} flush>
      <ul>
        {shown.map((s) => (
          <Signal key={s.fingerprint} signal={s} receiver={receiver} now={now} open={!workload && signals.length === 1} />
        ))}
      </ul>
      {signals.length > shown.length && (
        <div className="border-t border-border px-4 py-2.5">
          <Button variant="outline" size="sm" onClick={() => setAll(true)}>Show all {formatCount(signals.length)}</Button>
        </div>
      )}
      {signalCount > signals.length && (all || signals.length <= FIRST) && (
        <p className="border-t border-border px-4 py-2.5 text-13 text-muted-foreground">
          {formatCount(signalCount - signals.length)} more are only in {serviceName(receiver)}.
        </p>
      )}
    </Panel>
  );
}
