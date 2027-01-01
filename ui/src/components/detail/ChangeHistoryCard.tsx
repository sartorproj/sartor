import type { ReactNode } from 'react';
import { ExternalLink, GitPullRequest } from 'lucide-react';
import { Link } from 'react-router';
import { triggerResultView, triggerSummary, type ChangedTargets, type ChangedTrigger, type ChangeVerificationView, type ChangeView } from '@/lib/changeHistory';
import { pluralCount, TONE_TEXT } from '@/lib/format';
import { RESOURCE_LABELS } from '@/lib/tailoringDetail';
import { cn } from '@/lib/utils';
import { PhasePill } from '../changes/PhasePill';
import { Pill, type PillTone } from '../ops';
import { Button } from '../ui/button';
import { Panel } from '../Page';

const STATE_TONES: Record<string, PillTone> = { merged: 'good', open: 'info', closed: 'neutral' };

const day = (d: Date) => d.toLocaleString(undefined, { dateStyle: 'medium', timeStyle: 'short' });

function BeforeAfter({ label, before, after, children }: { label: string; before: string; after: string; children?: ReactNode }) {
  return (
    <div className="min-w-0">
      <dt className="text-xs text-muted-foreground">{label}</dt>
      <dd className="font-mono text-13 tabular-nums">
        <span className="text-muted-foreground">{before}</span>
        <span aria-hidden className="text-muted-foreground"> → </span>
        <span className="sr-only"> to </span>
        <span className="text-foreground">{after}</span>
        {children}
      </dd>
    </div>
  );
}

function Verification({ verification: v, after }: { verification: ChangeVerificationView; /** "merge" */ after: string }) {
  const multi = v.evidence.length > 1;
  return (
    <div className="mt-3 rounded-md border border-border bg-panel px-3 py-2.5">
      <p className="flex flex-wrap items-baseline gap-x-2 gap-y-1 text-13 text-muted-foreground">
        <Pill tone={v.tone}>{v.label}</Pill>
        <span className="min-w-0 [overflow-wrap:anywhere]">{v.message ?? `After the ${after}`}</span>
      </p>
      {v.evidence.map((e) => (
        <div key={e.container} className="mt-2">
          {multi && <div className="mb-1 font-mono text-xs text-muted-foreground">{e.container || '(unnamed)'}</div>}
          <dl className="grid gap-x-6 gap-y-1.5 sm:grid-cols-2 lg:grid-cols-4">
            {e.signals.map((s) => (
              <BeforeAfter key={s.label} {...s} />
            ))}
          </dl>
        </div>
      ))}
      {v.evidence.length > 0 && (
        <p className="mt-1.5 text-xs text-muted-foreground">
          {v.baselinePeriod ? `In the ${v.baselinePeriod} before the ${after}` : `Before the ${after}`} → since the rollout.
        </p>
      )}
    </div>
  );
}

function Targets({ scaling: { path, targets, liveAt } }: { scaling: ChangedTargets }) {
  return (
    <div className="mt-3">
      <p className="mb-1 text-xs text-muted-foreground [overflow-wrap:anywhere]">
        Scaling targets{path && <> in <span className="font-mono">{path}</span></>}
        {liveAt && ` · in the cluster since ${day(liveAt)}`}
      </p>
      <dl className="grid gap-x-6 gap-y-1.5 sm:grid-cols-2">
        {targets.map((t) => (
          <BeforeAfter
            key={t.key}
            label={`${RESOURCE_LABELS[t.resource]}${t.container ? ` of container ${t.container}` : ''}, ${t.autoscaler}`}
            before={[t.before, t.base].filter(Boolean).join(' ')}
            after={t.after ?? 'Not known'}
          />
        ))}
      </dl>
    </div>
  );
}

function Trigger({ trigger: t }: { trigger: ChangedTrigger }) {
  const result = triggerResultView(t);
  return (
    <div className="mt-3">
      <p className="mb-1 flex flex-wrap items-center gap-x-2 gap-y-1 text-xs text-muted-foreground [overflow-wrap:anywhere]">
        <span>
          {triggerSummary(t)}
          {t.appliedAt && ` · in the cluster since ${day(t.appliedAt)}`}
        </span>
        {result && <Pill tone={result.tone}>{result.label}</Pill>}
      </p>
      {(t.fallbackReplicas !== undefined || t.url) && (
        <dl className="grid gap-x-6 gap-y-1.5 sm:grid-cols-2">
          {t.fallbackReplicas !== undefined && (
            <div className="min-w-0">
              <dt className="text-xs text-muted-foreground">Fallback</dt>
              <dd className="font-mono text-13 tabular-nums text-foreground">{t.fallbackReplicas === 0 ? (t.action === 'added' ? 'None' : 'Taken out') : pluralCount(t.fallbackReplicas, 'pod')}</dd>
            </div>
          )}
          {t.url && (
            <div className="min-w-0">
              <dt className="text-xs text-muted-foreground">Address in the cluster</dt>
              <dd className="font-mono text-13 text-foreground [overflow-wrap:anywhere]">{t.url}</dd>
            </div>
          )}
        </dl>
      )}
    </div>
  );
}

/** The values before and after, per container, and how the workload did with them. */
export function ChangeValues({ change }: { change: ChangeView }) {
  const multi = change.containers.length > 1;
  return (
    <>
      {change.containers.length === 0 ? (
        !change.trigger && <p className="mt-1.5 text-xs text-muted-foreground">The values were not recorded for this change.</p>
      ) : (
        change.containers.map((c) => (
          <div key={c.name} className="mt-2">
            {multi && <div className="mb-1 font-mono text-xs text-muted-foreground">{c.name || '(unnamed)'}</div>}
            <dl className="grid gap-x-6 gap-y-1.5 sm:grid-cols-2 lg:grid-cols-4">
              {c.values.map((v) => (
                <BeforeAfter key={v.field} label={v.label} before={v.before} after={v.written}>
                  <span className={cn('ml-2 text-xs', TONE_TEXT[v.tone])}>{v.change}</span>
                </BeforeAfter>
              ))}
            </dl>
          </div>
        ))
      )}
      {change.scaling && <Targets scaling={change.scaling} />}
      {change.trigger && <Trigger trigger={change.trigger} />}
      {change.verification && <Verification verification={change.verification} after={change.phase ? 'change' : 'merge'} />}
    </>
  );
}

function Change({ change }: { change: ChangeView }) {
  return (
    <li className="border-t border-border px-4 py-3">
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-13">
        {change.url ? (
          <a href={change.url} target="_blank" rel="noopener noreferrer" className="inline-flex items-center gap-1 font-medium text-primary hover:underline">
            {change.title}
            <ExternalLink className="h-3 w-3" />
          </a>
        ) : (
          <span className="font-medium text-foreground">{change.title}</span>
        )}
        {change.phase ? (
          <PhasePill phase={change.phase} inCluster />
        ) : (
          <Pill tone={Object.hasOwn(STATE_TONES, change.state) ? STATE_TONES[change.state] : 'neutral'}>
            <GitPullRequest />
            {change.state}
          </Pill>
        )}
        {change.otherTarget && <span className="min-w-0 text-muted-foreground [overflow-wrap:anywhere]">for {change.otherTarget}, the target at that time</span>}
        <span className="text-muted-foreground">
          {[
            change.createdAt && `${change.phase ? 'from' : 'opened'} ${day(change.createdAt)}`,
            change.mergedAt && `${change.phase ? 'for new pods since' : 'merged'} ${day(change.mergedAt)}`,
            change.rolledOutAt && `live since ${day(change.rolledOutAt)}`,
            change.commit && `commit ${change.commit}`,
          ]
            .filter(Boolean)
            .join(' · ')}
        </span>
        {change.id && (
          <Link to={`/changes/${encodeURIComponent(change.id)}`} className="text-primary hover:underline" aria-label={`Details of ${change.title}`}>
            Details
          </Link>
        )}
        {change.total && <span className="font-mono tabular-nums text-muted-foreground md:ml-auto">{change.total}</span>}
      </div>
      <ChangeValues change={change} />
    </li>
  );
}

export interface ChangeHistoryCardProps {
  changes: ChangeView[];
  /** How far back they go, as a sentence. */
  kept: string;
  /** Loads older ones; undefined when these are all. */
  onMore?: () => void;
  loadingMore?: boolean;
  /** Why older ones, or all, are missing. */
  error?: string;
}

/** What Sartor wrote to Git for this workload, or an agent applied: the values before and after, per change. */
export function ChangeHistoryCard({ changes, kept, onMore, loadingMore, error }: ChangeHistoryCardProps) {
  return (
    <Panel id="changes" title="Change history" note={kept} flush>
      <ul>
        {changes.map((c) => (
          <Change key={c.key} change={c} />
        ))}
      </ul>
      {error && (
        <p role="alert" className="border-t border-border px-4 py-2.5 text-13 text-warn [overflow-wrap:anywhere]">
          Could not load the changes: {error}
        </p>
      )}
      {onMore && (
        <div className="border-t border-border px-2 py-2">
          <Button variant="ghost" size="sm" onClick={onMore} disabled={loadingMore}>
            {loadingMore ? 'Loading…' : 'Show older changes'}
          </Button>
        </div>
      )}
      {changes.some((c) => c.state === 'open') && (
        <p className="border-t border-border px-4 py-2.5 text-xs text-muted-foreground">Without --track-pull-requests the controller does not notice a merge, and the change stays listed as open.</p>
      )}
    </Panel>
  );
}
