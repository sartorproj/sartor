import { useQueries } from '@tanstack/react-query';
import { Link } from 'react-router';
import { BrakeButtons } from '@/components/changes/BrakeButtons';
import { BrakeLine } from '@/components/changes/BrakeLine';
import { Notices } from '@/components/changes/Notices';
import { UndoButton } from '@/components/changes/UndoButton';
import { CodeBlock } from '@/components/CopyButton';
import { errorMessage } from '@/components/detail/usageQueries';
import { Page, Panel } from '@/components/Page';
import { Pill } from '@/components/ops';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { mayStopChanges } from '@/lib/access';
import { isAway } from '@/lib/agent';
import { brakeFor, brakesOf, endStopCommand, hasApplying, isPartlyUndone, namespaceState, placeOf, stageOf, type Place } from '@/lib/applying';
import { pluralCount } from '@/lib/format';
import { withClusters, workloadPath } from '@/lib/paths';
import { inClusters, useSelectedClusters, useServer } from '@/lib/server';
import { isFinal, isUnavailable, type Schemas } from '@/lib/v2/client';
import { applyingQuery } from '@/lib/v2/queries';

function ChangeLine({ change, place: { stopped, undoWaits } }: { change: Schemas['ApplyingNamespace']['changes'][number]; place: Place }) {
  const { info } = useServer();
  const [selected] = useSelectedClusters();
  const { workload: w } = change;
  const { label, tone, hint } = stageOf(change.phase, change.active);
  const rest = isPartlyUndone(change);
  const over = !rest && ['Undoing', 'Undone', 'Superseded'].includes(change.phase);
  return (
    <li className="flex flex-wrap items-center gap-x-4 gap-y-2 border-t border-border py-2 first:border-t-0">
      <div className="min-w-0 flex-1 basis-56">
        <Link to={withClusters(workloadPath(w), selected)} className="font-medium hover:underline [overflow-wrap:anywhere]">
          {w.name}
        </Link>
        <p className="text-13 text-muted-foreground">
          {w.kind}. {!change.active ? 'New pods get the values of the workload.' : stopped ? 'New pods get the values of the workload until the changes go on.' : 'New pods get other values than the workload says.'}
          {!change.known && " This server doesn't have the change, perhaps because its database was restored from a backup."}
        </p>
      </div>
      <Pill tone={tone} title={hint}>
        {label}
      </Pill>
      {change.known && (
        <Link to={withClusters(`/changes/${encodeURIComponent(change.id)}`, selected)} className="text-13 text-primary hover:underline" aria-label={`Details of the change of ${w.namespace}/${w.name}`}>
          Details
        </Link>
      )}
      {!over && mayStopChanges(info, w) && <UndoButton size="sm" change={change.id} workload={`${w.namespace}/${w.name}`} rest={rest} waits={undoWaits} />}
    </li>
  );
}

function NamespaceSection({ data, namespace: n }: { data: Schemas['Applying']; namespace: Schemas['ApplyingNamespace'] }) {
  const { cluster, brakes } = data;
  const place = placeOf(data, n.name);
  const { label, tone, text, ends } = place.state;
  const { own, whole } = brakesOf(brakes, n.name);
  // By what was asked for last. The agent can take a while to say that it goes on.
  const level = n.stoppedInCluster ? 'stop' : (brakeFor(brakes, n.name)?.level ?? (n.pausedByAgent ? 'pause' : undefined));
  return (
    <section aria-label={`${n.name}, ${cluster}`} className="grid gap-2 border-t border-border px-4 py-3">
      <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2">
        <h3 className="flex min-w-0 flex-wrap items-center gap-2 font-medium">
          <span className="[overflow-wrap:anywhere]">{n.name}</span> <Pill tone={tone}>{label}</Pill>
        </h3>
        <BrakeButtons cluster={cluster} namespace={n.name} level={level} ends={own ?? (n.pausedByAgent && !whole && !n.stoppedInCluster ? 'agent' : undefined)} whole={whole} pausedByAgent={n.pausedByAgent ? [n.name] : undefined} />
      </div>
      {text && (
        <p className="text-13 text-muted-foreground">
          {text}
          {ends === 'cluster' && ` It is for the whole cluster, so it ends above.${own ? ` Until then, ending the ${own.level} of this namespace changes nothing.` : ''}`}
        </p>
      )}
      {own && <BrakeLine brake={own} />}
      {ends === 'kubectl' && <CodeBlock text={endStopCommand(n.name)} what={`the command that ends the stop in ${n.name}`} />}
      {n.notices.length > 0 && <Notices notices={n.notices} />}
      {n.changes.length > 0 ? (
        <ul>
          {n.changes.map((c) => (
            <ChangeLine key={c.id} change={c} place={place} />
          ))}
        </ul>
      ) : (
        <p className="text-13 text-muted-foreground">Nothing was changed here yet.</p>
      )}
    </section>
  );
}

function ClusterPanel({ cluster, data, error, onRetry }: { cluster: Schemas['Cluster']; data?: Schemas['Applying']; error: unknown; onRetry: () => void }) {
  const whole = data?.brakes.find((b) => !b.namespace);
  return (
    <Panel title={cluster.name} note={data && <BrakeButtons cluster={cluster.name} level={whole?.level} ends={whole} pausedByAgent={data.namespaces.filter((n) => n.pausedByAgent).map((n) => n.name)} />} flush>
      {isAway(cluster.agent) && (
        <State kind="away" title="The agent is away">
          This is what it reported last. It is told about an undo, a pause or a stop as soon as it is back. To stop it before that, use kubectl in the cluster.
        </State>
      )}
      {!!error && (
        <State kind={isUnavailable(error) ? 'outdated' : 'away'} title="The state of the changes can't be loaded" action={!isFinal(error) && <Button onClick={onRetry}>Try again</Button>}>
          {errorMessage(error)}
        </State>
      )}
      {!data ? (
        !error && <Loading what={`the changes in ${cluster.name}`} rows={3} />
      ) : (
        <>
          {whole && (
            <div className="border-t border-border px-4 py-3">
              <p className="font-medium">All changes in this cluster are {whole.level === 'stop' ? 'stopped' : 'paused'}.</p>
              <BrakeLine brake={whole} />
            </div>
          )}
          {!data.canApply && (
            <State kind="partial" title="The agent can't apply changes now">
              It misses something that it needs, or was started without the right to change pods. This is what it reported last, and new pods can still get the values below. An undo, a pause or a stop waits until it can apply changes again.
            </State>
          )}
          {data.namespaces.map((n) => (
            <NamespaceSection key={n.name} data={data} namespace={n} />
          ))}
          {data.namespaces.length === 0 && (
            <State kind="empty" title="Nothing was changed yet">
              The namespaces are here once the agent has applied something.
            </State>
          )}
        </>
      )}
    </Panel>
  );
}

function sentenceOf(all: Schemas['Applying'][]): string {
  const namespaces = all.flatMap(({ brakes, namespaces }) => namespaces.map((n) => namespaceState(n, brakes)));
  const active = all.flatMap((a) => a.namespaces.flatMap((n) => (n.stopped ? [] : n.changes))).filter((c) => c.active).length;
  const held = namespaces.filter((s) => s.tone === 'bad' || s.tone === 'warn').length;
  const first = active === 0 ? 'No workload has values without Git now.' : `${pluralCount(active, 'workload')} ${active === 1 ? 'has' : 'have'} values that aren't in Git.`;
  return `${first}${held > 0 ? ` The changes are held up in ${pluralCount(held, 'namespace')}.` : ''}`;
}

/** What agents apply without a pull request, by cluster and namespace, and where it is paused or stopped. */
export default function WithoutGit() {
  const { clusters } = useServer();
  const [selected] = useSelectedClusters();
  const found = clusters.filter((c) => inClusters(selected, c.name) && hasApplying(c));
  const answers = useQueries({ queries: found.map((c) => applyingQuery(c.name)) });
  const known = answers.flatMap(({ data }) => data ?? []);
  return (
    <Page title="Changes without Git" sentence={known.length > 0 ? sentenceOf(known) : 'What agents give to pods without a pull request.'} clusters="switch">
      {found.length === 0 ? (
        <Panel flush>
          <State kind="off" title="No agent applies changes here">
            It is off by default. An agent needs to be installed with the right to change pods in some namespaces, and a policy has to choose it instead of pull requests. Somebody has to approve each change, unless the policy applies what Sartor recommends without that.
          </State>
        </Panel>
      ) : (
        found.map((c, i) => <ClusterPanel key={c.name} cluster={c} data={answers[i].data} error={answers[i].error} onRetry={answers[i].refetch} />)
      )}
    </Page>
  );
}
