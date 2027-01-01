import { useState, type ReactNode } from 'react';
import { AlertTriangle, GitPullRequest } from 'lucide-react';
import { Link } from 'react-router';
import { useMutation } from '@tanstack/react-query';
import { mayOverride } from '@/lib/access';
import { webUrl } from '@/lib/changeHistory';
import { autoscalerName, blockerNodesPath, blockerTitle, effectOf, objectText, reasonText, savingText, shortList, togetherText, workloadsText, type Blocker, type ObjectRef } from '@/lib/consolidation';
import { gitFixText } from '@/lib/draining';
import { formatCount, pluralCount } from '@/lib/format';
import { useServer } from '@/lib/server';
import { cn } from '@/lib/utils';
import { apiV2 } from '@/lib/v2/api';
import type { Schemas } from '@/lib/v2/client';
import { errorMessage } from '../detail/usageQueries';
import { TextField } from '../FormField';
import { Pill } from '../ops';
import { Button } from '../ui/button';
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogTitle, DialogTrigger } from '../ui/dialog';

/** What it is, which object to change, and whose pods it holds. */
function BlockerWhat({ blocker: b, cluster, hidden }: { blocker: Blocker; cluster?: boolean; /** The search found a workload that isn't listed. */ hidden?: boolean }) {
  const effect = effectOf(b.effect);
  const workloads = workloadsText(b);
  const small = 'mt-0.5 text-xs text-muted-foreground';
  return (
    <div className="min-w-0 [overflow-wrap:anywhere]">
      <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
        <span className="font-medium text-foreground">{blockerTitle(b.code)}</span>
        {b.effect !== 'blocks' && (
          <Pill tone={effect.tone} title={effect.hint}>
            {effect.label}
          </Pill>
        )}
      </div>
      <div className="mt-0.5 truncate font-mono text-xs text-foreground" title={objectText(b.object)}>
        {objectText(b.object)}
      </div>
      {!!b.related?.length && <div className={small}>Also {b.related.map(objectText).join(', ')}</div>}
      <p className="mt-1 text-muted-foreground">{b.message}</p>
      {workloads && (
        <p className={small} title={b.workloads?.map(objectText).join('\n')}>
          Holds pods of {workloads}
        </p>
      )}
      {hidden && <p className={small}>The search matches one of the {formatCount(b.workloadCount)} workloads that aren’t all listed.</p>}
      {cluster && (
        <p className={cn(small, 'truncate')} title={b.cluster}>
          {b.cluster}
        </p>
      )}
      <p className={small}>
        {autoscalerName(b.autoscaler)}
        {' · '}
        {b.resolvedAt ? `gone since ${new Date(b.resolvedAt).toLocaleDateString()}, first seen ${new Date(b.since).toLocaleDateString()}` : `since ${new Date(b.since).toLocaleDateString()}`}
      </p>
    </div>
  );
}

function BlockerHolds({ blocker: b }: { blocker: Blocker }) {
  const nodes = pluralCount(b.nodes, 'node');
  return (
    <div className="flex items-baseline gap-x-2 whitespace-nowrap lg:block">
      {b.resolvedAt || b.nodes === 0 ? (
        nodes
      ) : (
        <Link to={blockerNodesPath(b)} className="text-primary hover:underline">
          {nodes}
        </Link>
      )}
      {b.pods > 0 && <div className="text-xs text-muted-foreground">{pluralCount(b.pods, 'pod')}</div>}
    </div>
  );
}

function BlockerFix({ blocker: { fix, effect, cluster, code, object, resolvedAt } }: { blocker: Blocker }) {
  if (!fix) return <span className="text-muted-foreground">{effect === 'temporary' ? 'Goes by itself' : 'No fix known'}</span>;
  return (
    <div className="min-w-0 [overflow-wrap:anywhere]">
      <p>{fix.text}</p>
      {fix.warning && (
        <p className="mt-1 flex items-start gap-1.5 text-xs text-warn">
          <AlertTriangle aria-hidden className="mt-0.5 h-3 w-3 shrink-0" />
          <span>{fix.warning}</span>
        </p>
      )}
      {!resolvedAt && <FixInGit cluster={cluster} code={code} object={object} fix={fix} />}
    </div>
  );
}

/** What fixing only this blocker saves, or why nothing. */
function BlockerSaving({ blocker: b }: { blocker: Blocker }) {
  const alone = savingText(b.alone, b.currency);
  const together = togetherText(b);
  const others = b.otherBlockers ?? [];
  return (
    <div className="min-w-0 [overflow-wrap:anywhere]">
      {alone ? (
        <>
          {alone.amount && <div className="font-mono font-medium tabular-nums text-good">{alone.amount}</div>}
          <div className={alone.amount ? 'text-xs text-muted-foreground' : 'text-muted-foreground'}>{alone.nodes}</div>
        </>
      ) : (
        <span className="text-muted-foreground" title={others.map((o) => `${blockerTitle(o.code)}: ${objectText(o.object)}`).join('\n') || undefined}>
          {others.length > 0 ? `Nothing alone, only together with ${shortList(others.map((o) => objectText(o.object)), b.otherBlockerCount ?? 0, 2)}` : reasonText(b.reason)}
        </span>
      )}
      {together && <p className="mt-1 text-xs text-muted-foreground">{together}</p>}
    </div>
  );
}

const GRID = 'lg:grid lg:grid-cols-[minmax(0,2fr)_5rem_minmax(0,1.6fr)_minmax(0,1.2fr)] lg:gap-x-6';
const LABELS = { holds: 'Holds', fix: 'Fix', saving: 'Saves if only this is fixed' };

/** Each has its label beside it where there is no room for the row of labels above. */
function Part({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="min-w-0">
      <div className="text-xs text-muted-foreground lg:sr-only">{label}</div>
      {children}
    </div>
  );
}

/** One row for each thing to fix, in the order of the server. On narrow screens the parts are below each other. */
export function BlockerList({ blockers, cluster, hidden }: { blockers: Blocker[]; cluster?: boolean; hidden?: (blocker: Blocker) => boolean }) {
  return (
    <div className="text-13">
      <div aria-hidden className={cn('hidden border-b border-border px-4 py-2 text-xs font-medium text-muted-foreground', GRID)}>
        <span>Blocker</span>
        <span>{LABELS.holds}</span>
        <span>{LABELS.fix}</span>
        <span>{LABELS.saving}</span>
      </div>
      <ul className="divide-y divide-border">
        {blockers.map((b) => (
          <li key={b.id} className={cn('grid gap-y-3 px-4 py-3', GRID)}>
            <BlockerWhat blocker={b} cluster={cluster} hidden={hidden?.(b)} />
            <Part label={LABELS.holds}>
              <BlockerHolds blocker={b} />
            </Part>
            <Part label={LABELS.fix}>
              <BlockerFix blocker={b} />
            </Part>
            <Part label={LABELS.saving}>
              <BlockerSaving blocker={b} />
            </Part>
          </li>
        ))}
      </ul>
    </div>
  );
}

/** Offers the fix of a blocker as a pull request. Nothing where the server can't change it in Git or the caller may not. */
export function FixInGit({ cluster, code, object, fix }: { cluster: string; code: string; object: ObjectRef; fix?: Schemas['ConsolidationFix'] }) {
  const { info } = useServer();
  const [open, setOpen] = useState(false);
  const [path, setPath] = useState('');
  const file = path.trim();
  const propose = useMutation({ mutationFn: () => apiV2.proposeBlockerFix(cluster, { code, object, ...(file && { path: file }) }) });
  if (!fix?.git || info?.missing.some((m) => m.feature === 'gitWriteback') || !mayOverride(info, { cluster, namespace: object.namespace ?? '' })) return null;
  const isBudget = object.kind === 'PodDisruptionBudget';
  const pr = propose.data;
  const url = webUrl(pr?.url);
  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        setOpen(next);
        if (next) propose.reset();
      }}
    >
      <DialogTrigger asChild>
        <Button variant="outline" size="sm" className="mt-2" aria-label={`Fix in Git: ${objectText(object)}`}>
          <GitPullRequest /> Fix in Git
        </Button>
      </DialogTrigger>
      <DialogContent>
        <DialogTitle>Fix “{blockerTitle(code)}” in Git?</DialogTitle>
        <DialogDescription>
          Sartor opens a pull request for {objectText(object)}. {gitFixText(fix.git)} Nothing changes in the cluster until somebody merges it.
        </DialogDescription>
        {fix.warning && <p className="border-l-2 border-warn pl-3 [overflow-wrap:anywhere]">{fix.warning}</p>}
        {pr ? (
          <p role="status" className="border-l-2 border-good pl-3 [overflow-wrap:anywhere]">
            {pr.created ? 'The pull request is open' : 'There is an open pull request for this already'}:{' '}
            {url ? (
              <a href={url} target="_blank" rel="noopener noreferrer" className="text-primary underline underline-offset-2">
                #{pr.number} {pr.title}
                <span className="sr-only"> (opens in a new tab)</span>
              </a>
            ) : (
              `#${pr.number} ${pr.title}`
            )}
          </p>
        ) : (
          <TextField
            label="File in the repository"
            hint={isBudget ? 'A disruption budget is often in another file than its workload. Without one, Sartor looks in the file of the workload.' : 'Only needed when the manifest isn’t where Sartor writes the recommendations.'}
            value={path}
            onChange={setPath}
            placeholder="apps/example/budget.yaml"
          />
        )}
        {propose.error && (
          <p role="alert" className="text-bad [overflow-wrap:anywhere]">
            There is no pull request: {errorMessage(propose.error)}
          </p>
        )}
        <DialogFooter>
          <Button variant="ghost" onClick={() => setOpen(false)}>
            {pr ? 'Close' : 'Cancel'}
          </Button>
          {!pr && (
            <Button disabled={propose.isPending} onClick={() => propose.mutate()}>
              {propose.isPending ? 'Opening…' : 'Open a pull request'}
            </Button>
          )}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
