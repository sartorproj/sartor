import type { ReactNode } from 'react';
import { useQuery } from '@tanstack/react-query';
import { Link } from 'react-router';
import { ErrorNote } from '@/components/AnalyticsNotes';
import { CodeBlock } from '@/components/CopyButton';
import { Facts, Page, Panel, type Fact } from '@/components/Page';
import { Pill } from '@/components/ops';
import { SettingRow } from '@/components/SettingRow';
import { Loading, State } from '@/components/State';
import { Button } from '@/components/ui/button';
import { Urgent } from '@/components/Urgent';
import { limitText } from '@/lib/access';
import { checkedText, gitConnection, metricsConnection, toolConnection, type Connection, type ConnectionState } from '@/lib/connections';
import { displayText, formatCount, pluralCount } from '@/lib/format';
import { metricsSource } from '@/lib/metricsSource';
import { useServer } from '@/lib/server';
import { settingValue } from '@/lib/sizing';
import { atelierSummary } from '@/lib/v2/adapters';
import { isProblem, type Schemas } from '@/lib/v2/client';
import { clustersQuery, discoveryQuery, settingsQuery } from '@/lib/v2/queries';
import type { Settings as SettingsV2 } from '@/lib/v2/settings';

const STATES: Record<ConnectionState, { tone: 'good' | 'bad' | 'neutral'; word: string }> = {
  works: { tone: 'good', word: 'Works' },
  failed: { tone: 'bad', word: 'Failed' },
  unchecked: { tone: 'neutral', word: 'Not checked' },
  off: { tone: 'neutral', word: 'Off' },
};

interface Row extends Connection {
  name: string;
  /** Where it is, or what is read. */
  detail?: string;
  /** In how many clusters it works. */
  clusters?: { working: number; all: number };
}

/** The server hides credentials in URLs, and sends an empty one when it cannot tell what to hide. */
const address = (url: unknown) => displayText(url, '') || 'The address is not set, or not a valid URL.';

function connectionsOf(settings: SettingsV2, info: Schemas['ServerInfo'] | undefined, clusters: Schemas['Cluster'][] | undefined, scans: Schemas['ClusterDiscovery'][] | undefined): Row[] {
  const source = metricsSource(atelierSummary(settings));
  const each = source.clusters ?? [];
  const { argoCD, flux, openCost } = settings;
  return [
    { name: 'Metrics', ...metricsConnection(settings, { clusters, scans }), detail: [address(source.url), source.preset].filter(Boolean).join(', '), clusters: each.length > 1 ? { working: each.filter((c) => c.connected).length, all: each.length } : undefined },
    { name: 'Git', ...gitConnection(settings, info) },
    ...(argoCD.enabled ? [{ name: 'Argo CD', ...toolConnection('Argo CD', argoCD.connected) }] : []),
    ...(flux.enabled ? [{ name: 'Flux', label: 'Flux', state: 'works' as const, text: 'Sartor may read the resources of Flux, and warns when a merge may not reach a workload.' }] : []),
    ...(openCost.enabled ? [{ name: 'OpenCost', ...toolConnection('OpenCost', openCost.connected), detail: address(openCost.url) }] : []),
  ];
}

function Connections({ rows, now }: { rows: Row[]; now: number }) {
  return (
    <Panel title="Connections" flush>
      <ul>
        {rows.map(({ name, label, state, text, warning, detail, checked, clusters }) => (
          <SettingRow key={name} name={name === label ? name : `${name}: ${label}`} value={<Pill tone={warning ? 'warn' : STATES[state].tone}>{warning ? 'Look at it' : STATES[state].word}</Pill>}>
            <p className="max-h-40 overflow-y-auto whitespace-pre-wrap">{warning ?? text}</p>
            {clusters && state === 'works' && (
              <p>
                It works in {formatCount(clusters.working)} of {pluralCount(clusters.all, 'cluster')}.{' '}
                <Link to="/clusters" className="text-primary underline underline-offset-2">
                  See the clusters
                </Link>
              </p>
            )}
            {checked && <p>{checkedText(checked, now)}</p>}
            {detail && <p className="font-mono text-xs">{detail}</p>}
          </SettingRow>
        ))}
      </ul>
    </Panel>
  );
}

function FactPanel({ title, facts, note }: { title: string; facts: Array<Fact | false | undefined | ''>; note?: ReactNode }) {
  const shown = facts.filter((f): f is Fact => !!f);
  if (shown.length === 0) return null;
  return (
    <Panel title={title} flush>
      <Facts layout="rows" facts={shown} />
      {note && <p className="border-t border-border px-4 py-2 text-13 text-muted-foreground">{note}</p>}
    </Panel>
  );
}

const mono = (value: string) => <span className="font-mono text-13">{value}</span>;

function Sizing({ settings: { analysisWindow, safetyRails: rails = {} } }: { settings: Schemas['Settings'] }) {
  const range = (min?: string, max?: string) => (min && max ? `${min} to ${max}` : min ? `At least ${min}` : `At most ${max}`);
  return (
    <FactPanel
      title="How Sartor sizes"
      facts={[
        !!analysisWindow && { label: 'Usage it looks at', value: `The last ${analysisWindow.replace(/^168h(0m0s)?$/, '7 days')}` },
        !!(rails.minCPU || rails.maxCPU) && { label: 'CPU requests', value: range(rails.minCPU, rails.maxCPU) },
        !!(rails.minMemory || rails.maxMemory) && { label: 'Memory requests', value: range(rails.minMemory, rails.maxMemory) },
      ]}
      note={
        <>
          For all workloads.{' '}
          <Link to="/policies" className="text-primary underline underline-offset-2">
            Policies
          </Link>{' '}
          set something else for some of them.
        </>
      }
    />
  );
}

function PullRequests({ rules }: { rules: Schemas['Settings']['pullRequests'] }) {
  if (!rules) return null;
  return (
    <FactPanel
      title="Pull requests"
      facts={[
        rules.minChangePercent !== undefined && { label: 'Smallest change', value: `${rules.minChangePercent}%` },
        rules.maxChangePercent !== undefined && { label: 'Largest change', value: settingValue('maxChangePercent', rules.maxChangePercent), note: 'unless a strategy or policy says otherwise' },
        !!rules.cooldownPeriod && { label: 'Time between two', value: rules.cooldownPeriod },
        !!rules.baseBranch && { label: 'Base branch', value: mono(rules.baseBranch) },
        !!rules.branchPrefix && { label: 'Branches start with', value: mono(rules.branchPrefix) },
        !!rules.labels?.length && { label: 'Labels', value: rules.labels.join(', ') },
      ]}
    />
  );
}

const DATABASES: Record<string, string> = { ready: 'Works', none: 'None', unavailable: 'Not available' };
const FEATURES: Record<string, string> = { gitWriteback: 'Pull requests', discovery: 'Search for workloads', policies: 'Policies', accessRules: 'Access rules', agents: 'Agents of other clusters', apiKeys: 'API keys', longHistory: 'Usage of the past', webhooks: 'Webhooks of Git', auditEvents: 'History of who did what' };

function Server({ info }: { info: Schemas['ServerInfo'] }) {
  const { caller } = info;
  const limit = limitText(info);
  return (
    <Panel title="This server" flush>
      <Facts
        layout="rows"
        facts={[
          { label: 'Version', value: info.version },
          { label: 'Runs in', value: info.cluster },
          { label: 'Database', value: DATABASES[info.database] ?? info.database },
          { label: 'You are', value: caller.authenticated ? (caller.role ?? 'signed in') : 'not signed in', note: limit && `only for ${limit}` },
        ]}
      />
      {info.missing.length > 0 && (
        <ul aria-label="Not turned on">
          {info.missing.map((m) => (
            <SettingRow key={m.feature} name={FEATURES[m.feature] ?? m.feature} value={<Pill>Off</Pill>}>
              {m.reason}
            </SettingRow>
          ))}
        </ul>
      )}
    </Panel>
  );
}

function HowToChange() {
  return (
    <Panel title="Change these settings" id="change" tabIndex={-1}>
      <div className="grid gap-3">
        <p className="text-muted-foreground">
          They are in the Atelier, a resource in the cluster of the server. With Helm, set them under <code className="rounded bg-muted px-1 font-mono text-foreground">atelier.spec</code> in your values, then:
        </p>
        <CodeBlock text="helm upgrade sartor oci://ghcr.io/sartorproj/charts/sartor -n sartor-system -f values.yaml --wait" what="the command for Helm" />
        <p className="text-muted-foreground">
          Without Helm, the{' '}
          <Link to="/generator?kind=atelier" className="text-primary underline underline-offset-2">
            YAML generator
          </Link>{' '}
          writes an Atelier. Tokens and passwords belong into Secrets, never into this UI. After you replace a token in its Secret, Sartor checks it again by itself.
        </p>
      </div>
    </Panel>
  );
}

const list = (names: string[]) => (names.length < 2 ? names.join('') : `${names.slice(0, -1).join(', ')} and ${names.at(-1)}`);

function sentenceOf(rows: Row[]): string {
  const failed = rows.filter((r) => r.state === 'failed');
  if (failed.length > 0) return `${list(failed.map((r) => r.label))} ${failed.length === 1 ? "doesn't" : "don't"} work. ${failed.length === rows.length ? '' : rows.some((r) => r.warning) ? 'Something else needs a look.' : 'The rest is fine.'}`.trim();
  if (rows.some((r) => r.warning)) return 'Sartor can work, but something needs a look.';
  const unknown = rows.filter((r) => r.state === 'unchecked');
  if (unknown.length > 0) return `Nothing is known to be wrong. ${list(unknown.map((r) => r.label))} ${unknown.length === 1 ? 'was' : 'were'} not checked.`;
  return rows.some((r) => r.state === 'off') ? 'Everything works. Sartor only recommends and opens no pull requests.' : 'All connections work.';
}

const awaitsCheck = (settings: SettingsV2) => {
  const { type, connected, reason } = settings.gitProvider;
  return metricsSource(atelierSummary(settings)).connected === undefined || (!!type && connected === undefined && !reason);
};

export default function Settings() {
  const { info } = useServer();
  const { data: settings, error, refetch, dataUpdatedAt } = useQuery({
    ...settingsQuery(),
    // The first check comes soon after the start.
    refetchInterval: ({ state }) => (state.data && awaitsCheck(state.data) ? 10_000 : false),
  });
  const { data: clusters } = useQuery(clustersQuery());
  const looks = !!info && !info.missing.some((m) => m.feature === 'discovery');
  const { data: scans } = useQuery({ ...discoveryQuery(), enabled: looks });
  const missing = isProblem(error, 'atelier_not_found');
  const rows = settings && !missing ? connectionsOf(settings, info, clusters?.items, scans?.items) : [];
  const urgent = rows.find((r) => r.state === 'failed') ?? rows.find((r) => r.warning);

  let body;
  if (missing)
    body = (
      <>
        <Panel>
          <State kind="off" className="p-0" title="There is no Atelier yet" action={<Button asChild><Link to="/">Set up Sartor</Link></Button>}>
            It says where the metrics are and how Sartor opens pull requests. The Helm chart creates one when <code className="rounded bg-muted px-1 font-mono text-foreground">metrics.url</code> is set.
          </State>
        </Panel>
        {info && <Server info={info} />}
      </>
    );
  else if (!settings) body = error ? <ErrorNote error={error} onRetry={() => void refetch()} what="the settings" /> : <Loading what="the settings" />;
  else
    body = (
      <>
        {urgent && (
          <Urgent tone={urgent.state === 'failed' ? 'bad' : 'warn'} title={urgent.state === 'failed' ? `${urgent.label} doesn't work` : `${urgent.label} needs a look`} action={<Button asChild><a href="#change">How to change it</a></Button>}>
            <p className="line-clamp-4">{urgent.warning ?? urgent.text}</p>
          </Urgent>
        )}
        <Connections rows={rows} now={dataUpdatedAt} />
        <div className="grid grid-cols-1 items-start gap-4 lg:grid-cols-2">
          <Sizing settings={settings} />
          <PullRequests rules={settings.pullRequests} />
          {info && <Server info={info} />}
          {!!settings.targetKinds?.length && (
            <Panel title="More kinds of workloads" flush>
              <ul>
                {settings.targetKinds.map((t) => (
                  <SettingRow key={t.definition} name={t.definition} value={t.state}>
                    {t.message}
                  </SettingRow>
                ))}
              </ul>
            </Panel>
          )}
        </div>
        <HowToChange />
      </>
    );

  return (
    <Page title="Settings" sentence={missing ? 'Sartor has no settings yet, so it analyzes nothing.' : rows.length > 0 ? sentenceOf(rows) : undefined}>
      {body}
    </Page>
  );
}
