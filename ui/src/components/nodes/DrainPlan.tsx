import { useState, type ReactNode, type FormEvent } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { AlertTriangle, Check, OctagonX, X } from 'lucide-react';
import { mayOverride } from '@/lib/access';
import { actorText } from '@/lib/changePhase';
import { autoscalerName, objectText, age, blockerTitle } from '@/lib/consolidation';
import { drainProblem, drainState, mayStopDrain, podState, type Drain, type Plan, type Draining } from '@/lib/draining';
import { pluralCount, when } from '@/lib/format';
import { formatMoney } from '@/lib/pricing';
import { useServer } from '@/lib/server';
import { apiV2 } from '@/lib/v2/api';
import { sentence } from '@/lib/words';
import { MAX_REASON } from '../changes/UndoButton';
import { FormField, TextField } from '../FormField';
import { Pill } from '../ops';
import { Facts, Panel, type Fact } from '../Page';
import { State } from '../State';
import { Button } from '../ui/button';
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogTitle, DialogTrigger } from '../ui/dialog';
import { Textarea } from '../ui/textarea';
import { FixInGit } from './BlockerParts';

const WARNING = 'rounded-md border border-warn/30 bg-warn/10 px-3 py-2 text-13 text-warn [overflow-wrap:anywhere]';

type Pod = Plan['evict'][number];

const keyOf = ({ namespace, name }: { namespace: string; name: string }) => `${namespace}/${name}`;

/** Every pod that is evicted, in the order in which it happens. None is left out, because this is what is approved. */
function Evicted({ drain: d }: { drain: Drain }) {
  const states = new Map(d.progress?.pods.map((p) => [keyOf(p), p.state]));
  const { evict } = d.plan;
  if (evict.length === 0) return <p className="text-13 text-muted-foreground">No pod has to be evicted.</p>;
  return (
    <ol className="divide-y divide-border rounded-md border border-border text-13">
      {evict.map((p: Pod, i) => {
        const state = states.get(keyOf(p));
        const look = state === undefined ? undefined : podState(state);
        return (
          <li key={p.uid} className="grid gap-x-4 gap-y-1 px-3 py-2 @2xl:grid-cols-[1.5rem_minmax(0,1.4fr)_minmax(0,1fr)_13rem]">
            <span className="text-muted-foreground tabular-nums @max-2xl:hidden">{i + 1}</span>
            <div className="min-w-0 [overflow-wrap:anywhere]">
              <span className="font-mono text-xs text-foreground">{keyOf(p)}</span>
              <div className="text-xs text-muted-foreground">{objectText(p.workload)}</div>
              {!!p.dataLost?.length && (
                <div className="mt-0.5 flex items-start gap-1.5 text-xs text-warn">
                  <AlertTriangle aria-hidden className="mt-0.5 h-3 w-3 shrink-0" />
                  Loses what is in {p.dataLost.join(', ')}
                </div>
              )}
            </div>
            <div className="min-w-0 text-muted-foreground [overflow-wrap:anywhere]">{p.fitsOn ? <>Fits on <span className="font-mono text-xs text-foreground">{p.fitsOn}</span></> : 'Where it fits isn’t known'}</div>
            <div className="@2xl:text-right">{look && <Pill tone={look.tone}>{look.label}</Pill>}</div>
          </li>
        );
      })}
    </ol>
  );
}

function facts(d: Drain): Fact[] {
  const list: Array<Fact | false | undefined> = [
    { label: 'Evicts', value: pluralCount(d.plan.evict.length, 'pod') },
    !!d.plan.autoscaler && { label: 'Removed by', value: autoscalerName(d.plan.autoscaler), note: d.plan.pool && `pool ${d.plan.pool}` },
    d.price && { label: 'Node costs', value: `${formatMoney(d.price.perMonth, d.price.currency)} a month`, note: d.price.basis === 'estimated' ? 'estimated' : undefined },
    { label: 'Asked for by', value: d.requestedBy ? actorText(d.requestedBy) : 'Sartor itself' },
    d.state === 'planned' ? { label: 'Checked', value: when(d.checkedAt) } : d.progress && { label: 'Began', value: when(d.progress.startedAt) },
  ];
  return list.filter((f): f is Fact => !!f);
}

function Decide({ cluster, drain: d }: { cluster: string; drain: Drain }) {
  const client = useQueryClient();
  const [comment, setComment] = useState('');
  const [missing, setMissing] = useState(false);
  const a = d.approval!;
  const { approve = false, reject = false, message } = a.mayDecide ?? {};
  const text = comment.trim();
  const tooLong = text.length > MAX_REASON ? `At most ${MAX_REASON} characters` : undefined;
  const decide = useMutation({
    mutationFn: (doing: 'approve' | 'reject') =>
      doing === 'approve' ? apiV2.approveDrain(cluster, d.id, { digest: a.digest, ...(text && { comment: text }) }) : apiV2.rejectDrain(cluster, d.id, { digest: a.digest, comment: text }),
    onSuccess: (now) => client.setQueryData(['v2', 'draining', cluster], now),
    onError: () => client.invalidateQueries({ queryKey: ['v2', 'draining', cluster] }),
  });
  const start = (doing: 'approve' | 'reject') => {
    if (decide.isPending) return;
    if (doing === 'reject' && !text) return setMissing(true);
    setMissing(false);
    decide.mutate(doing);
  };
  return (
    <div className="space-y-3 border-t border-border pt-4">
      {!approve && <p className="text-13 [overflow-wrap:anywhere]">{sentence(message ?? 'You may not approve this')}</p>}
      {(approve || reject) && (
        <>
          <FormField label="Comment" error={tooLong ?? (missing && !text ? 'Say why you reject it' : undefined)} hint="Needed to reject. Everybody who can see the cluster can read it.">
            {(props) => <Textarea {...props} value={comment} onChange={(e) => setComment(e.target.value)} className="min-h-14 max-w-2xl" />}
          </FormField>
          <div className="flex flex-wrap gap-2">
            {approve && (
              <Button disabled={decide.isPending || !!tooLong} onClick={() => start('approve')}>
                <Check /> {decide.isPending && decide.variables === 'approve' ? 'Approving…' : 'Approve this plan'}
              </Button>
            )}
            {reject && (
              <Button variant="outline" disabled={decide.isPending || !!tooLong} onClick={() => start('reject')}>
                <X /> {decide.isPending && decide.variables === 'reject' ? 'Rejecting…' : 'Keep the node'}
              </Button>
            )}
          </div>
          {approve && (
            <p className="max-w-[75ch] text-xs text-muted-foreground">
              The agent makes the plan again before it begins and before each pod, and stops when it is another one. Evicted pods can’t be put back: to roll back, it stops and uncordons the node.
            </p>
          )}
        </>
      )}
      {decide.error && (
        <p role="alert" className="text-13 text-bad [overflow-wrap:anywhere]">
          {drainProblem(decide.error, decide.variables === 'approve' ? 'Nothing was approved' : 'Nothing was rejected')}
        </p>
      )}
    </div>
  );
}

function Stop({ cluster, drain: d }: { cluster: string; drain: Drain }) {
  const client = useQueryClient();
  const [open, setOpen] = useState(false);
  const [why, setWhy] = useState('');
  const text = why.trim();
  const tooLong = text.length > MAX_REASON;
  const planned = d.state === 'planned';
  const stop = useMutation({
    mutationFn: () => apiV2.stopDrain(cluster, d.id, text),
    onSuccess: (now) => {
      client.setQueryData(['v2', 'draining', cluster], now);
      setOpen(false);
    },
  });
  return (
    <Dialog
      open={open}
      onOpenChange={(next) => {
        setOpen(next);
        if (next) stop.reset();
      }}
    >
      <DialogTrigger asChild>
        <Button variant="outline" size="sm">
          <OctagonX /> {planned ? 'Withdraw' : 'Stop'}
        </Button>
      </DialogTrigger>
      <DialogContent>
        <DialogTitle>
          {planned ? 'Withdraw the plan for' : 'Stop emptying'} {d.node}?
        </DialogTitle>
        <DialogDescription>{planned ? 'Nothing has changed in the cluster yet.' : 'No more pods are evicted, and the node is uncordoned. Pods that were evicted stay where they are.'}</DialogDescription>
        <FormField label="Why" hint="Not needed. Everybody who can see the cluster can read it." error={tooLong ? `At most ${MAX_REASON} characters` : undefined}>
          {(props) => <Textarea {...props} value={why} onChange={(e) => setWhy(e.target.value)} className="min-h-14" />}
        </FormField>
        {stop.error && (
          <p role="alert" className="text-bad [overflow-wrap:anywhere]">
            {drainProblem(stop.error, 'That didn’t work')}
          </p>
        )}
        <DialogFooter>
          <Button variant="ghost" onClick={() => setOpen(false)}>
            Cancel
          </Button>
          <Button variant="destructive" disabled={stop.isPending || tooLong} onClick={() => stop.mutate()}>
            {stop.isPending ? 'Asking…' : planned ? 'Withdraw the plan' : 'Stop and uncordon'}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

/** The plan as it would be or is executed. `outdated` is for one that the server doesn't have any more. */
export function CurrentDrain({ cluster, drain: d, outdated, onNewest, children }: { cluster: string; drain: Drain; outdated: boolean; onNewest: () => void; children?: ReactNode }) {
  const { info } = useServer();
  const { label, tone } = drainState(d);
  const a = d.approval;
  const stays = d.plan.stay.length;
  const message = d.progress?.message;
  return (
    <Panel title={d.state === 'planned' ? `Plan for ${d.node}` : `Emptying ${d.node}`} note={<Pill tone={tone}>{label}</Pill>}>
      <div className="space-y-4">
        {outdated && (
          <div role="alert" className={`space-y-2 ${WARNING}`}>
            <p>This plan is old: the server has another one by now, or none. Nobody can approve what is shown here any more.</p>
            <Button variant="outline" size="sm" onClick={onNewest}>
              Show it as it is now
            </Button>
          </div>
        )}
        {children}
        <Facts facts={facts(d)} />
        {d.dryRun && <p className="text-13 text-muted-foreground">This is a dry run. With the mode on, exactly this would wait for an approval. Nothing of it happens now.</p>}
        {message && <p role="status" className="text-13 [overflow-wrap:anywhere]">{sentence(message)}</p>}
        {d.stop && (
          <p className={WARNING}>
            {actorText(d.stop.by)} asked to stop it on {when(d.stop.at)}{d.stop.message ? `: ${sentence(d.stop.message)}` : '.'}
          </p>
        )}
        {d.error && <p className={WARNING}>The agent couldn’t be asked, and is asked again: {sentence(d.error)}</p>}
        <div className="space-y-2">
          <h3 className="text-13 font-medium">{d.state === 'planned' ? 'Cordons the node, and then evicts one pod after the other' : 'Pods, one after the other'}</h3>
          <Evicted drain={d} />
          {stays > 0 && (
            <details className="text-13 text-muted-foreground">
              <summary className="cursor-pointer">{pluralCount(stays, 'pod')} that go with the node, such as those of DaemonSets</summary>
              <ul className="mt-1 space-y-0.5 pl-4 font-mono text-xs [overflow-wrap:anywhere]">
                {d.plan.stay.map((p) => (
                  <li key={p.uid}>{keyOf(p)}</li>
                ))}
              </ul>
            </details>
          )}
        </div>
        {a?.decision && (
          <p className="text-13 text-muted-foreground [overflow-wrap:anywhere]">
            {a.state === 'rejected' ? 'Rejected' : 'Approved'} by {actorText(a.decision.by)} on {when(a.decision.at)}{a.decision.comment ? `: ${sentence(a.decision.comment)}` : '.'}
          </p>
        )}
        {a?.state === 'pending' && !outdated && <Decide key={a.digest} cluster={cluster} drain={d} />}
        {!outdated && !d.stop && !d.dryRun && !(a?.state === 'pending' && a.mayDecide?.reject) && mayStopDrain(info, cluster) && <Stop cluster={cluster} drain={d} />}
      </div>
    </Panel>
  );
}

/** Asks for the plan of one node. That changes nothing in the cluster. */
function Ask({ draining: d }: { draining: Draining }) {
  const client = useQueryClient();
  const [node, setNode] = useState('');
  const ask = useMutation({
    mutationFn: () => apiV2.requestDrain(d.cluster, node.trim()),
    onSuccess: (now) => {
      client.setQueryData(['v2', 'draining', d.cluster], now);
      setNode('');
    },
  });
  const send = (e: FormEvent) => {
    e.preventDefault();
    if (node.trim() && !ask.isPending) ask.mutate();
  };
  return (
    <form onSubmit={send} className="border-t border-border px-4 py-3">
      <div className="flex max-w-xl flex-wrap items-end gap-2">
        <div className="min-w-48 flex-1">
          <TextField label="Plan another node" value={node} onChange={setNode} placeholder="Name of the node" />
        </div>
        <Button type="submit" variant="outline" disabled={!node.trim() || ask.isPending}>
          {ask.isPending ? 'Asking…' : 'Make a plan'}
        </Button>
      </div>
      <p className="mt-1.5 text-xs text-muted-foreground">It replaces a plan that nobody has approved yet, and changes nothing in the cluster.</p>
      {ask.error && (
        <p role="alert" className="mt-2 text-13 text-bad [overflow-wrap:anywhere]">
          {drainProblem(ask.error, 'There is no plan')}
        </p>
      )}
    </form>
  );
}

function Blockers({ cluster, plan }: { cluster: string; plan: Plan }) {
  return (
    <ul className="space-y-2 text-13">
      {plan.blockers.map((b, i) => (
        <li key={i} className="min-w-0 [overflow-wrap:anywhere]">
          <span className="font-medium">{blockerTitle(b.code)}</span>
          {b.temporary && <Pill tone="info" className="ml-2">Temporary</Pill>}
          <span className="ml-2 font-mono text-xs text-muted-foreground">{objectText(b.object)}</span>
          <p className="text-muted-foreground">{b.message}</p>
          {b.fix && <p>{b.fix.text}</p>}
          <FixInGit cluster={cluster} code={b.code} object={b.object} fix={b.fix} />
        </li>
      ))}
    </ul>
  );
}

const ROW = 'grid gap-x-6 gap-y-2 border-t border-border px-4 py-3 @2xl:grid-cols-[16rem_minmax(0,1fr)]';

/** What came of the last look for a node that can go. */
export function DrainSearch({ draining: d, now }: { draining: Draining; now: number }) {
  const { info } = useServer();
  const { search: s } = d;
  return (
    <Panel title="Nodes that can’t go" note={s.at && `${pluralCount(s.nodes, 'node')} checked ${age(s.at, now)}`} flush>
      {s.wanted && <p role="status" className="border-t border-border px-4 py-3 text-13">The agent makes the plan for {s.wanted}.</p>}
      {s.error && (
        <State kind="away" title="The agent didn’t answer the last time">
          {sentence(s.error)} It is asked again.
        </State>
      )}
      {!s.at && !s.error && (
        <State kind="empty" title="The first check is on its way">
          The agent looks at all nodes, and begins with the most expensive ones.
        </State>
      )}
      {s.at && s.blocked.length === 0 && !s.error && <p className="border-t border-border px-4 py-3 text-13 text-muted-foreground">Nothing keeps the nodes that were checked.</p>}
      <ul>
        {s.blocked.map((p) => (
          <li key={p.nodeUID} className={ROW}>
            <span className="font-mono text-xs [overflow-wrap:anywhere]">{p.node}</span>
            <Blockers cluster={d.cluster} plan={p} />
          </li>
        ))}
      </ul>
      {mayOverrideAll(info, d.cluster) && <Ask draining={d} />}
    </Panel>
  );
}

/** Operator for the whole cluster. A namespace "" is only held by grants without namespaces. */
const mayOverrideAll = (info: Parameters<typeof mayOverride>[0], cluster: string) => mayOverride(info, { cluster, namespace: '' });

export function DrainHistory({ draining: d }: { draining: Draining }) {
  if (d.last.length === 0) return null;
  return (
    <Panel title="Before" flush>
      <ul>
        {d.last.map((e) => {
          const { label, tone } = drainState(e);
          return (
            <li key={e.id} className={ROW}>
              <div className="min-w-0 space-y-1">
                <div className="font-mono text-xs [overflow-wrap:anywhere]">{e.node}</div>
                <Pill tone={tone}>{label}</Pill>
              </div>
              <div className="min-w-0 space-y-2 text-13 [overflow-wrap:anywhere]">
                <p className="text-muted-foreground">
                  {e.endedAt && `${when(e.endedAt)}. `}
                  {e.message && sentence(e.message)}
                </p>
                {e.result === 'blocked' && <Blockers cluster={d.cluster} plan={e.plan} />}
              </div>
            </li>
          );
        })}
      </ul>
    </Panel>
  );
}
