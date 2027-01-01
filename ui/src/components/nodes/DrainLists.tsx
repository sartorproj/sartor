import { useState, type FormEvent } from 'react';
import { useMutation, useQueryClient } from '@tanstack/react-query';
import { mayOverride } from '@/lib/access';
import { age, blockerTitle, objectText } from '@/lib/consolidation';
import { drainProblem, drainState, type Draining, type Plan } from '@/lib/draining';
import { pluralCount, when } from '@/lib/format';
import { useServer } from '@/lib/server';
import { apiV2 } from '@/lib/v2/api';
import { sentence } from '@/lib/words';
import { TextField } from '../FormField';
import { Pill } from '../ops';
import { Panel } from '../Page';
import { State } from '../State';
import { Button } from '../ui/button';
import { FixInGit } from './FixInGit';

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
