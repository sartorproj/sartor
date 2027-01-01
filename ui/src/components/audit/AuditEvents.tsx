import { useState, type ReactNode } from 'react';
import { ChevronRight } from 'lucide-react';
import { Link } from 'react-router';
import { actionText, attempts, objectPath, objectText, removedMembers, resultOf, typeText, valueText, type AuditEvent } from '@/lib/audit';
import { actorText } from '@/lib/changePhase';
import { pluralCount } from '@/lib/format';
import { cn } from '@/lib/utils';
import { Pill } from '../ops';
import type { SetFilters } from './AuditFilterBar';

const link = 'text-primary hover:underline';

function Detail({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="grid grid-cols-1 gap-x-4 py-1 sm:grid-cols-[9rem_minmax(0,1fr)]">
      <dt className="text-muted-foreground">{label}</dt>
      <dd className="min-w-0 [overflow-wrap:anywhere]">{children}</dd>
    </div>
  );
}

function Details({ event: e, set, only }: { event: AuditEvent; set: SetFilters; /** Whether only its operation is shown already. */ only: boolean }) {
  const path = objectPath(e.object);
  const name = objectText(e.object);
  const filter = (text: string, patch: Parameters<SetFilters>[0]) => (
    <button type="button" className={link} onClick={() => set(patch)}>
      {text}
    </button>
  );
  const details = Object.entries(e.details ?? {}).filter(([key]) => key !== 'attempts' || !attempts(e));
  const objectKey = e.object.name || e.object.id;
  return (
    <dl className="border-t border-border/60 bg-muted/40 px-5 py-3 text-13">
      {e.result === 'started' && !only && (
        <Detail label="Result">
          This event was written before the change was made. The result follows as another event. If there is none, the server stopped in between, and nobody knows how it ended.
          {e.operationId && <> {filter('Show the result', { operationId: e.operationId, result: '', action: '', range: '', from: '', to: '' })}</>}
        </Detail>
      )}
      {e.reason && <Detail label="Reason">{e.reason}</Detail>}
      <Detail label="Time">{new Date(e.time).toLocaleString(undefined, { dateStyle: 'full', timeStyle: 'long' })}</Detail>
      <Detail label="Action">
        <span className="font-mono">{e.action}</span> · {filter('Only this action', { action: e.action })}
      </Detail>
      <Detail label="By">
        {actorText(e.actor)}
        {e.actor.id && <span className="text-muted-foreground"> ({e.actor.id})</span>}
        {(e.actor.id || e.actor.name) && <> · {filter('Only from here', { actor: e.actor.id || e.actor.name })}</>}
      </Detail>
      {(e.actor.origin || e.actor.client) && (
        <Detail label="Through">
          {e.actor.origin}
          {e.actor.client && <span title="Clients choose this name themselves"> {e.actor.origin && '· '}calls itself {e.actor.client}</span>}
        </Detail>
      )}
      {e.actor.credentialId && e.actor.credentialId !== e.actor.id && <Detail label="Key, token or session">{e.actor.credentialId}</Detail>}
      {e.address && <Detail label="IP address">{e.address}</Detail>}
      <Detail label={typeText(e.object.type)}>
        {path && name ? (
          <Link to={path} className={link}>
            {name}
          </Link>
        ) : (
          name || <span className="text-muted-foreground">No name</span>
        )}
        {e.object.id && e.object.id !== name && <span className="text-muted-foreground"> ({e.object.id})</span>}
        {objectKey && <> · {filter('Only about this', { object: objectKey, objectType: e.object.type })}</>}
      </Detail>
      {e.object.cluster && <Detail label="Cluster">{e.object.cluster}</Detail>}
      {e.object.namespace && <Detail label="Namespace">{e.object.namespace}</Detail>}
      {!!e.changes?.length && (
        <Detail label="What changed">
          <ul className="space-y-0.5">
            {e.changes.map((c, i) => (
              <li key={i}>
                <span className="font-mono">{c.field}</span>: <span className="text-muted-foreground">{valueText(c.from)}</span> → {valueText(c.to)}
              </li>
            ))}
          </ul>
        </Detail>
      )}
      {details.map(([key, value]) => (
        <Detail key={key} label={key}>
          <span className="font-mono">{valueText(value)}</span>
        </Detail>
      ))}
      {e.requestId && <Detail label="Request">{e.requestId}</Detail>}
      {e.operationId && (
        <Detail label="Operation">
          {e.operationId}
          {!only && <> · {filter('Only this operation', { operationId: e.operationId })}</>}
        </Detail>
      )}
    </dl>
  );
}

function Event({ event: e, showCluster, set, only, open: initial }: { event: AuditEvent; showCluster: boolean; set: SetFilters; only: boolean; open: boolean }) {
  const [open, setOpen] = useState(initial);
  const result = resultOf(e.result);
  const again = attempts(e);
  const removed = removedMembers(e);
  const at = new Date(e.time);
  return (
    <li>
      <button type="button" aria-expanded={open} onClick={() => setOpen(!open)} className="flex w-full items-start gap-3 px-3 py-2.5 text-left text-13 hover:bg-accent/40 focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-inset focus-visible:ring-ring sm:px-5">
        <ChevronRight aria-hidden className={cn('mt-0.5 h-3.5 w-3.5 shrink-0 text-muted-foreground transition-transform', open && 'rotate-90')} />
        <span className="grid min-w-0 flex-1 grid-cols-1 gap-x-4 gap-y-0.5 md:grid-cols-[10.5rem_minmax(0,1fr)_minmax(0,14rem)]">
          <time dateTime={e.time} className="whitespace-nowrap text-xs leading-5 text-muted-foreground">
            {at.toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'medium' })}
          </time>
          <span className="min-w-0">
            <span className="font-medium">{actionText(e.action)}</span> <span className="line-clamp-2 text-muted-foreground [overflow-wrap:anywhere]">{[objectText(e.object), showCluster && e.object.cluster && e.object.type !== 'cluster' && `in ${e.object.cluster}`].filter(Boolean).join(' ')}</span>
            {again > 0 && <span className="block text-xs text-muted-foreground">and {pluralCount(again, 'more time')} within a minute</span>}
            {removed !== undefined && <span className="block text-xs text-muted-foreground">{pluralCount(removed, 'membership')} removed, until the provider sends them again</span>}
            {e.reason && <span className="line-clamp-2 text-xs text-bad [overflow-wrap:anywhere]">{e.reason}</span>}
          </span>
          <span className="truncate text-muted-foreground" title={actorText(e.actor)}>
            {actorText(e.actor)}
          </span>
        </span>
        <span className="flex shrink-0 justify-end md:w-20">
          <Pill tone={result.tone}>{result.label}</Pill>
        </span>
      </button>
      {open && <Details event={e} set={set} only={only} />}
    </li>
  );
}

export function AuditEvents({ events, showCluster, set, operationId, open = false }: { events: AuditEvent[]; showCluster: boolean; set: SetFilters; operationId?: string; /** Starts with all details shown. */ open?: boolean }) {
  return (
    <ul aria-label="Audit events" className="divide-y divide-border overflow-hidden rounded-lg border border-border bg-card">
      {events.map((e) => (
        <Event key={e.id} event={e} showCluster={showCluster} set={set} only={!!operationId} open={open} />
      ))}
    </ul>
  );
}
