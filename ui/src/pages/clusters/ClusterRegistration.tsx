import { useEffect, useState, type FormEvent, type ReactNode } from 'react';
import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query';
import { Check, CircleDashed, TriangleAlert, X } from 'lucide-react';
import { Link, useParams } from 'react-router';
import { CodeBlock } from '@/components/CopyButton';
import { errorMessage } from '@/components/detail/usageQueries';
import { SelectField, TextField } from '@/components/FormField';
import { Page, Panel } from '@/components/Page';
import { SettingRow } from '@/components/SettingRow';
import { State } from '@/components/State';
import { StepPanel } from '@/components/Steps';
import { Button } from '@/components/ui/button';
import { useShownOnce } from '@/components/useShownOnce';
import { Label } from '@/components/ui/label';
import { Switch } from '@/components/ui/switch';
import { BadRequestError } from '@/lib/api';
import { acceptsAgents, mayAddClusters, mayRenewTokens } from '@/lib/access';
import { agentState } from '@/lib/agent';
import { helmCommand, joinOf, refusalOf } from '@/lib/agentInstall';
import { clusterPath } from '@/lib/paths';
import { useServer } from '@/lib/server';
import { cn } from '@/lib/utils';
import { apiV2 } from '@/lib/v2/api';
import { isProblem, isUnavailable, type Schemas } from '@/lib/v2/client';
import { clustersQuery } from '@/lib/v2/queries';

type Registration = Schemas['ClusterRegistration'];

const LIFETIMES = [
  { value: '60', label: '1 hour' },
  { value: '480', label: '8 hours' },
  { value: '1440', label: '1 day' },
  { value: '10080', label: '7 days' },
];

const SOURCES = [
  { value: 'auto', label: 'Automatic: in the cluster if there are metrics' },
  { value: 'agent', label: 'In the cluster, read by its agent' },
  { value: 'central', label: 'Central, as set in the Atelier' },
];

const POLL_MS = 3_000;

function useNow() {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    const timer = setInterval(() => setNow(Date.now()), 10_000);
    return () => clearInterval(timer);
  }, []);
  return now;
}

/** Follows the agent after its token was made. `before` is how it was then, for one that was here already. */
function useJoined(cluster: string) {
  const client = useQueryClient();
  const [before] = useState(() => client.getQueryData<Schemas['ClusterList']>(['v2', 'clusters'])?.items.find((c) => c.name === cluster)?.agent);
  const { data } = useQuery({ ...clustersQuery(), refetchInterval: POLL_MS });
  const agent = data?.items.find((c) => c.name === cluster)?.agent;
  const state = joinOf(agent, before);
  return { state, joined: state !== 'waiting' && state !== 'refused', agent, refusal: refusalOf(agent, before) };
}

function CheckRow({ ok, name, children }: { ok?: boolean; name: string; children: ReactNode }) {
  const [Icon, tone, word] = ok === undefined ? [CircleDashed, 'text-muted-foreground', 'Not yet'] : ok ? [Check, 'text-good', 'Works'] : [X, 'text-bad', 'Failed'];
  return (
    <SettingRow
      name={name}
      value={
        <span className={cn('inline-flex items-center gap-1.5 text-13 font-medium', tone)}>
          <Icon aria-hidden className="size-4 shrink-0" />
          {word}
        </span>
      }
    >
      {children}
    </SettingRow>
  );
}

/** The token and what to run. The server never shows them again, so nothing but this page has them. */
export function RegistrationResult({ registration: r, onAnother, first, metrics = 'auto' }: { registration: Registration; onAnother?: () => void; /** The number of the first step. */ first: number; metrics?: string }) {
  const expired = Date.parse(r.tokenExpiresAt) <= useNow();
  const [way, setWay] = useState<'kubectl' | 'helm'>('kubectl');
  const { state, joined, agent, refusal } = useJoined(r.cluster);
  const left = useShownOnce(!joined && !expired);
  if (left) return null;
  const until = new Date(r.tokenExpiresAt).toLocaleString();
  const lost = expired && !joined;
  return (
    <>
      <StepPanel number={first} title={`Install the agent in ${r.cluster}`} state={joined ? 'done' : lost ? 'problem' : 'next'}>
        {joined ? (
          <p className="text-muted-foreground">The agent used its token. The token is worth nothing now.</p>
        ) : lost ? (
          <div className="grid gap-3">
            <p role="alert" className="text-muted-foreground">
              The token expired on {until}. If the agent hasn&apos;t connected, get another one.
            </p>
            {onAnother && (
              <Button className="w-fit" onClick={onAnother}>
                Get another token
              </Button>
            )}
          </div>
        ) : (
          <div className="grid gap-4">
            <p role="alert" className="flex items-start gap-2 text-warn">
              <TriangleAlert aria-hidden className="mt-0.5 size-4 shrink-0" />
              <span className="min-w-0 [overflow-wrap:anywhere]">Copy this now: the token is shown only once. It works for one agent, until {until}. Whoever has it can connect as this cluster.</span>
            </p>
            {r.servers.length === 0 && <p className="text-warn">The server doesn&apos;t know its own address, so there is an example address below. Replace it with one that the agent can reach.</p>}
            <div role="group" aria-label="How to install it" className="flex flex-wrap gap-2">
              {(['kubectl', 'helm'] as const).map((w) => (
                <Button key={w} type="button" size="sm" variant="outline" aria-pressed={way === w} className="aria-pressed:border-primary aria-pressed:text-primary" onClick={() => setWay(w)}>
                  With {w === 'helm' ? 'Helm' : 'kubectl'}
                </Button>
              ))}
            </div>
            {way === 'kubectl' ? (
              <ol className="grid gap-4">
                {r.commands.map((c, i) => (
                  <li key={i} className="min-w-0">
                    <p className="mb-1.5 text-muted-foreground [overflow-wrap:anywhere]">{c.description}</p>
                    <CodeBlock text={c.command} what={`command ${i + 1}`} />
                  </li>
                ))}
              </ol>
            ) : (
              <div className="grid gap-2">
                <p className="text-muted-foreground">
                  Run this in {r.cluster}. {metrics === 'central' ? 'The usage comes from the central metrics, so it needs no address for them.' : 'Use the address of the metrics in that cluster, or leave the last line out when the central metrics have them.'}
                </p>
                <CodeBlock text={helmCommand(r, metrics)} what="the command for Helm" />
                <p className="text-13 text-muted-foreground">Not in a cluster that already has or had a Sartor controller or agent installed without Helm. Helm keeps the token in its release, so choose a short time for it.</p>
              </div>
            )}
          </div>
        )}
      </StepPanel>
      <StepPanel number={first + 1} title="Check the connection" state={state === 'ready' ? 'done' : state === 'noMetrics' || state === 'refused' ? 'problem' : lost ? 'waiting' : 'running'} word={state === 'waiting' && !lost ? 'Waiting for the agent' : undefined} flush>
        <ul aria-live="polite">
          <CheckRow name="Agent" ok={state === 'refused' ? false : joined || undefined}>
            {state === 'refused' ? (refusal ?? agentState(agent!).hint) : joined ? `Connected${agent?.version ? ` with version ${agent.version}` : ''}.` : 'This page notices by itself when it connects.'}
          </CheckRow>
          <CheckRow name="Usage metrics" ok={state === 'noMetrics' ? false : state === 'ready' || undefined}>
            {agent?.metrics?.error ?? (state === 'ready' ? `Sartor reads them ${agent?.metrics?.source === 'agent' ? 'through the agent' : 'from the central metrics'}.` : 'Checked with the first analysis.')}
          </CheckRow>
        </ul>
        <div className="border-t border-border p-4">
          <Button asChild variant={joined ? 'default' : 'outline'}>
            <Link to={clusterPath(r.cluster)}>{joined ? `Open ${r.cluster}` : 'Open the page of the cluster'}</Link>
          </Button>
        </div>
      </StepPanel>
    </>
  );
}

/** What somebody has to know before, beside the steps. */
function Beside() {
  return (
    <div className="grid gap-4">
      <Panel title="What you get" flush>
        <ul>
          <SettingRow name="Here">All workloads of the cluster in this UI, with their recommendations.</SettingRow>
          <SettingRow name="There">One agent that reads. It changes no workload.</SettingRow>
          <SettingRow name="Pull requests">Come from this server, so the cluster needs no access to Git.</SettingRow>
        </ul>
      </Panel>
      <Panel title="What it needs">
        <p className="text-muted-foreground">The agent opens the connection, so the new cluster must reach this server. From here nothing has to reach the cluster.</p>
      </Panel>
    </div>
  );
}

const WithSteps = ({ children }: { children: ReactNode }) => (
  <div className="grid grid-cols-1 items-start gap-4 xl:grid-cols-[minmax(0,1fr)_22rem]">
    <div className="grid min-w-0 gap-4">{children}</div>
    <Beside />
  </div>
);

function NotHere({ title, children }: { title: string; children: string }) {
  return (
    <State kind="forbidden" title={title} action={<Button asChild variant="outline"><Link to="/clusters">See the clusters</Link></Button>}>
      {children}
    </State>
  );
}

const TooOld = () => (
  <State kind="outdated" title="This Sartor server is too old for this">
    Update the server, or use <code className="rounded bg-muted px-1 font-mono text-foreground">server clusters</code> on the command line.
  </State>
);

function useRegistration<T>(request: (input: T) => Promise<Registration>) {
  const client = useQueryClient();
  return useMutation({
    mutationFn: request,
    // The answer has the token, so it goes when the page does.
    gcTime: 0,
    onSuccess: () => client.invalidateQueries({ queryKey: ['v2', 'clusters'] }),
  });
}

function NewClusterForm() {
  const [name, setName] = useState('');
  const [metricsSource, setMetricsSource] = useState('auto');
  const [metricsLabel, setMetricsLabel] = useState('');
  const [minutes, setMinutes] = useState('60');
  const [checked, setChecked] = useState(false);
  const [renew, setRenew] = useState(false);
  const create = useRegistration(apiV2.createCluster);
  const cluster = name.trim();
  // The only other text is the label, which the server takes as it is.
  const refused = create.error instanceof BadRequestError && create.variables?.name === cluster ? errorMessage(create.error) : undefined;

  if (isUnavailable(create.error)) return <TooOld />;
  if (create.data)
    return renew ? (
      <TokenForm cluster={create.data.cluster} />
    ) : (
      <WithSteps>
        <StepPanel number={1} title={`Name: ${create.data.cluster}`} state="done" />
        <RegistrationResult registration={create.data} metrics={metricsSource} first={2} onAnother={() => setRenew(true)} />
      </WithSteps>
    );
  const submit = (event: FormEvent) => {
    event.preventDefault();
    setChecked(true);
    if (!cluster || create.isPending) return;
    create.mutate({
      name: cluster,
      metricsSource: metricsSource as Schemas['MetricsSource'],
      ...(metricsSource !== 'agent' && metricsLabel.trim() && { metricsLabel: metricsLabel.trim() }),
      tokenMinutes: Number(minutes),
    });
  };
  return (
    <WithSteps>
      <StepPanel number={1} title="Name the cluster" state="next">
        <form onSubmit={submit} noValidate className="grid gap-4">
          <div className="max-w-md">
            <TextField label="Name" value={name} onChange={setName} error={checked && !cluster ? 'The cluster needs a name' : refused} placeholder="production-west" hint="Lower case letters, digits, - and . It can't be changed later." />
          </div>
          <details>
            <summary className="w-fit cursor-pointer select-none py-1 font-medium text-primary hover:underline">Metrics and token</summary>
            <div className="mt-3 grid grid-cols-1 gap-4 md:grid-cols-2">
              <SelectField label="Usage metrics" value={metricsSource} onChange={setMetricsSource} options={SOURCES} />
              {metricsSource !== 'agent' && <TextField label="Cluster label in the central metrics" value={metricsLabel} onChange={setMetricsLabel} placeholder={cluster || 'Same as the name'} hint="Only when the metrics call the cluster something else" />}
              <SelectField label="The token works for" value={minutes} onChange={setMinutes} options={LIFETIMES} />
            </div>
          </details>
          {create.error && !(create.error instanceof BadRequestError) && (
            <p role="alert" className="text-bad [overflow-wrap:anywhere]">
              Could not add the cluster: {errorMessage(create.error)}
              {isProblem(create.error, 'cluster_exists') && (
                <>
                  {' '}
                  <Link to={`${clusterPath(create.variables!.name)}/bootstrap-token`} className="underline underline-offset-2">
                    Get a new token for it
                  </Link>
                </>
              )}
            </p>
          )}
          <div className="flex flex-wrap gap-2">
            <Button type="submit" disabled={create.isPending}>
              {create.isPending ? 'Adding…' : 'Add cluster'}
            </Button>
            <Button asChild variant="ghost">
              <Link to="/clusters">Cancel</Link>
            </Button>
          </div>
        </form>
      </StepPanel>
      <StepPanel number={2} title="Install the agent" state="waiting" />
      <StepPanel number={3} title="Check the connection" state="waiting" />
    </WithSteps>
  );
}

function TokenForm({ cluster }: { cluster: string }) {
  const [minutes, setMinutes] = useState('60');
  const [replaces, setReplaces] = useState(false);
  const create = useRegistration((input: Schemas['NewBootstrapToken']) => apiV2.createBootstrapToken(cluster, input));
  if (isUnavailable(create.error)) return <TooOld />;
  if (create.data)
    return (
      <WithSteps>
        <StepPanel number={1} title="Create a token" state="done" />
        <RegistrationResult registration={create.data} first={2} onAnother={() => create.reset()} />
      </WithSteps>
    );
  return (
    <WithSteps>
      <StepPanel number={1} title="Create a token" state="next">
        <form
          className="grid gap-4"
          onSubmit={(event) => {
            event.preventDefault();
            if (!create.isPending) create.mutate({ replaces, tokenMinutes: Number(minutes) });
          }}
        >
          <p className="text-muted-foreground">For an agent whose token has expired, or that has to register again.</p>
          <div className="max-w-md">
            <SelectField label="The token works for" value={minutes} onChange={setMinutes} options={LIFETIMES} />
          </div>
          <div className="flex items-start gap-2.5">
            <Switch id="token-replaces" checked={replaces} onCheckedChange={setReplaces} aria-describedby="token-replaces-note" />
            <div>
              <Label htmlFor="token-replaces">The cluster was built again</Label>
              <p id="token-replaces-note" className="mt-1 text-13 text-muted-foreground">
                Another cluster may then take the place of the one that has this name now.
              </p>
            </div>
          </div>
          {create.error && (
            <p role="alert" className="text-bad [overflow-wrap:anywhere]">
              Could not create the token: {errorMessage(create.error)}
            </p>
          )}
          <div className="flex flex-wrap gap-2">
            <Button type="submit" disabled={create.isPending}>
              {create.isPending ? 'Creating…' : 'Create token'}
            </Button>
            <Button asChild variant="ghost">
              <Link to={clusterPath(cluster)}>Cancel</Link>
            </Button>
          </div>
        </form>
      </StepPanel>
      <StepPanel number={2} title={`Install the agent in ${cluster}`} state="waiting" />
      <StepPanel number={3} title="Check the connection" state="waiting" />
    </WithSteps>
  );
}

const NO_AGENTS = 'It has no certificate authority for them. The documentation of the server says how to set it up.';

export function NewCluster() {
  const { info } = useServer();
  return (
    <Page title="Add a cluster" sentence="An agent in the cluster sends its workloads to this server." crumbs={[{ label: 'Clusters', to: '/clusters' }]}>
      {!acceptsAgents(info) ? (
        <NotHere title="Agents can't connect to this server">{NO_AGENTS}</NotHere>
      ) : mayAddClusters(info) ? (
        <NewClusterForm />
      ) : (
        <NotHere title="Clusters can't be added here">You may not do it. The page of the clusters shows how the API and the command line do it.</NotHere>
      )}
    </Page>
  );
}

export function NewBootstrapToken() {
  const { cluster = '' } = useParams();
  const { info } = useServer();
  return (
    <Page title="New token" sentence={`Lets the agent of ${cluster} connect again.`} crumbs={[{ label: 'Clusters', to: '/clusters' }, { label: cluster, to: clusterPath(cluster) }]}>
      {!acceptsAgents(info) ? (
        <NotHere title="Agents can't connect to this server">{NO_AGENTS}</NotHere>
      ) : mayRenewTokens(info, cluster) ? (
        <TokenForm key={cluster} cluster={cluster} />
      ) : (
        <NotHere title="Tokens can't be created here">You may not do it. The page of the clusters shows how the API and the command line do it.</NotHere>
      )}
    </Page>
  );
}
