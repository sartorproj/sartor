import { describe, expect, test } from 'bun:test';
import type { ReactNode } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { MemoryRouter, Route, Routes } from 'react-router';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { ProblemError, type Schemas } from '@/lib/v2/client';
import { agent, change, cluster, effectiveSettings, identity, override, policy, scanOf, serverInfo } from '@/lib/v2/testFixtures';
import { workloadsQuery } from '@/lib/v2/queries';
import { sinceDay } from '@/lib/changePhase';
import ChangeDetail from '@/pages/changes/ChangeDetail';
import Changes from '@/pages/changes/Changes';
import { NewBootstrapToken, NewCluster, RegistrationResult } from '@/pages/clusters/ClusterRegistration';
import Overrides from '@/pages/policies/Overrides';
import Policies from '@/pages/policies/Policies';
import PolicyDetail from '@/pages/policies/PolicyDetail';
import { NewPolicy } from '@/pages/policies/PolicyEdit';
import Settings from '@/pages/settings/Settings';
import Workload from '@/pages/workloads/Workload';
import { beyondOneChange } from '@/lib/effective';
import { GIB } from '@/lib/resourceUnits';
import { WorkloadSettings } from './detail/WorkloadSettings';
import { ChangedMeanwhile } from './policies/ChangedMeanwhile';
import { PolicyPreview } from './policies/PolicyPreview';
import { ComingWorkloads } from './ComingWorkloads';
import { ServerProvider } from './ServerProvider';

const LONG = 'a'.repeat(63);
const ADMIN = serverInfo({ caller: { role: 'admin', authenticated: true } });
const VIEWER = serverInfo();
const NO_DATABASE = serverInfo({ database: 'none', caller: { role: 'admin', authenticated: false } });
const notHere = new ProblemError('Not implemented', 501, 'not_implemented');

type Data = Array<[key: unknown[], value: unknown]>;

function html(node: ReactNode, { info = ADMIN, data = [], url = '/', path }: { info?: Schemas['ServerInfo']; data?: Data; url?: string; path?: string } = {}) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, retryOnMount: false } } });
  client.setQueryData(['v2', 'server-info'], info);
  client.setQueryData(['v2', 'clusters'], { items: [cluster('example-east'), cluster('example-west')] });
  client.setQueryData(['v2', 'policy-presets'], { items: [{ name: 'careful', description: 'For what matters', settings: { minChangePercent: 20 }, guardrails: {} }] });
  for (const [key, value] of data) {
    if (value instanceof Error) client.getQueryCache().build(client, { queryKey: ['v2', ...key] }).setState({ status: 'error', error: value, fetchStatus: 'idle' });
    else client.setQueryData(['v2', ...key], value);
  }
  return renderToStaticMarkup(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[url]}>
        <ServerProvider>{path ? <Routes><Route path={path} element={node} /></Routes> : node}</ServerProvider>
      </MemoryRouter>
    </QueryClientProvider>,
  );
}
const strip = (s: string) =>
  s
    .replace(/<[^>]+>/g, ' ')
    .replace(/&#x27;/g, "'")
    .replace(/&quot;/g, '"')
    .replace(/\s+/g, ' ');
const text = (...args: Parameters<typeof html>) => strip(html(...args));
const pages = (...items: object[]) => ({ pages: [{ items }], pageParams: [undefined] });

describe('workloads that a policy selects but that are not added yet', () => {
  const missing = new ProblemError('There is no Tailoring', 404, 'not_found');
  const w = { cluster: 'example-east', namespace: 'apps', kind: 'Deployment', name: 'example-api', component: undefined };
  const applied = [{ name: 'all', priority: 1, enabled: true }] as unknown as Schemas['EffectiveSettings']['policies'];
  const page = (settings: Schemas['EffectiveSettings'], changes: Schemas['Change'][] = []) =>
    text(<Workload />, {
      url: '/clusters/example-east/namespaces/apps/workloads/Deployment/example-api',
      path: '/clusters/:cluster/namespaces/:namespace/workloads/:kind/:name/:tab?',
      data: [
        [['workload', w], missing],
        [['recommendation', w], missing],
        [['effective-settings', w], settings],
        [['changes', w], pages(...changes)],
      ],
    });
  const open = change({ id: 'chg_open', number: 23, phase: 'opened', url: 'https://git.example.com/23' });

  test('its page says that it takes a while, and what becomes of an open pull request', () => {
    const t = page(effectiveSettings({ policies: applied }), [open, { ...open, id: 'chg_same' }, change({ id: 'chg_old', number: 7, phase: 'merged' })]);
    expect(t).toContain('Recommendations are still coming');
    expect(t).not.toContain('no policy applies');
    expect(t.match(/PR #23 was open when Sartor last looked Sartor goes on with it/g)).toHaveLength(1);
    expect(t).not.toContain('PR #7 was open');
  });

  test('without a policy nothing comes, and nobody follows the pull request', () => {
    const t = page(effectiveSettings({ writes: { enabled: false, applyWith: 'pullRequest', blockedBy: [{ code: 'noTailoring', message: '' }] } }), [open]);
    expect(t).not.toContain('still coming');
    expect(t).toContain('no policy applies to it');
    expect(t).toContain("PR #23 was open when Sartor last looked Sartor doesn't follow it any more, so merge or close it yourself.");
  });

  test('the lists say how many are missing', () => {
    const now = new Date().toISOString();
    const banner = (total: number, ...others: Schemas['Cluster'][]) =>
      text(<ComingWorkloads />, {
        data: [
          [['clusters'], { items: [cluster('example-east', { lastAnalysis: now }), ...others] }],
          [['policies'], { items: [policy('all', { matching: 1500 })] }],
          [workloadsQuery().queryKey.slice(1), scanOf([], { total })],
        ],
      });
    expect(banner(36)).toContain('at least 1,464 more workloads');
    expect(banner(1500)).toBe('');
    expect(banner(36)).not.toContain('agent is away');
    expect(banner(36, cluster('example-west', { agent: agent('unreachable') }))).toContain('whose agent is away follow once it is back');
  });
});

describe('Policies page', () => {
  const page = (items: Schemas['Policy'][], info = ADMIN) => html(<Policies />, { info, data: [[['policies'], { items }]] });

  test('buttons only for those who may, and the API call for the others', () => {
    expect(page([])).toContain('href="/new-policy"');
    const readOnly = page([], VIEWER);
    expect(readOnly).not.toContain('href="/new-policy"');
    expect(readOnly).toContain('curl -X PUT');
    expect(page([], serverInfo({ caller: { role: 'operator', authenticated: true } }))).not.toContain('href="/new-policy"');
  });

  test('none, many, long names and one that is off', () => {
    expect(strip(page([]))).toContain('No policies yet');
    const many = page([...Array.from({ length: 200 }, (_, i) => policy(`p-${i}`, { priority: i + 1 })), policy(LONG, { priority: 900, enabled: false })]);
    expect(many).toContain(`title="${LONG}"`);
    expect(strip(many)).toContain(`${LONG} Off`);
    expect(strip(many)).toContain('p-199');
  });

  test('names the policies that contradict each other', () => {
    const t = strip(page([policy('big', { guardrails: { minCPU: '2' } }), policy('small', { priority: 5, guardrails: { maxCPU: '500m' } })]));
    expect(t).toContain('big wants at least 2 CPU, small at most 500m');
  });

  test('without a database, and a server without policies', () => {
    expect(text(<Policies />, { info: NO_DATABASE })).toContain('This needs a database');
    expect(text(<Policies />, { data: [[['policies'], notHere]] })).toContain('too old for this page');
    expect(text(<Policies />, { data: [[['policies'], new ProblemError('Boom', 500)]] })).toMatch(/Boom.*Retry/);
  });

  test('how many workloads each selects', () => {
    expect(strip(page([policy('p', { matching: 1234 })]))).toContain('1,234');
  });

  test('says that a limited key does not see all of them', () => {
    expect(strip(page([], serverInfo({ caller: { role: 'admin', authenticated: true, clusters: ['example-west'] } })))).toContain('only see example-west');
    const grants = [{ role: 'viewer' as const, clusters: ['example-west'], namespaces: ['shop'] }];
    expect(strip(page([], serverInfo({ caller: { role: 'viewer', authenticated: true, clusters: ['example-west'], grants } })))).toContain('only see namespace shop in cluster example-west');
  });
});

describe('a policy', () => {
  const page = (p: Schemas['Policy'] | Error, info = ADMIN) => html(<PolicyDetail />, { info, url: '/policies/p', path: '/policies/:policy', data: [[['policy', 'p'], p]] });

  test('can be changed by an admin, but not when it names clusters the key cannot see', () => {
    expect(page(policy('p'))).toContain('href="/policies/p/edit"');
    expect(page(policy('p'), VIEWER)).not.toContain('/edit');
    const shared = page(policy('p', { scope: { include: [{ clusters: ['example-west'] }], otherClusters: true } }), serverInfo({ caller: { role: 'admin', authenticated: true, clusters: ['example-west'] } }));
    expect(shared).not.toContain('/edit');
    expect(strip(shared)).toContain('Only an admin of all its clusters can change it');
    const hidden = strip(page(policy('p', { scope: { include: [{ clusters: ['example-west'] }], otherNamespaces: true } }), VIEWER));
    expect(hidden).toMatch(/also names namespaces that you may not see/);
    expect(hidden).not.toContain('Change or delete this policy');
  });

  test('the API calls carry the revision, and nothing that only the server sets', () => {
    const t = strip(page(policy('p', { mode: 'write' }), VIEWER));
    expect(t).toContain('If-Match: "3"');
    expect(t).toContain('policies:preview');
    expect(t).not.toContain('"updatedBy"');
  });

  test('says when it does not stop all changes', () => {
    const t = text(<PolicyDetail />, { url: '/policies/p', path: '/policies/:policy', data: [[['policy', 'p'], policy('p', { mode: 'recommend' })], [['policies'], { items: [policy('boss', { priority: 500, mode: 'write' })] }]] });
    expect(t).toMatch(/doesn't stop all changes.*boss \(500\)/);
  });

  test('shows the values of its preset', () => {
    expect(strip(page(policy('p', { preset: 'careful' })))).toContain('Smallest change 20% from the preset');
  });

  test('one that is not there', () => {
    expect(strip(page(new ProblemError('gone', 404, 'not_found')))).toContain('There is no policy p');
  });

  test('the form is only for those who may write', () => {
    expect(text(<NewPolicy />)).toContain('Preview the changes');
    expect(text(<NewPolicy />)).not.toContain('Create policy');
    expect(text(<NewPolicy />, { info: VIEWER })).toContain("Policies can't be changed here");
    expect(text(<NewPolicy />, { info: NO_DATABASE })).toContain('This needs a database');
  });
});

describe('what a policy would change', () => {
  test('says how many, and that the list is cut', () => {
    const items = Array.from({ length: 200 }, (_, i) => ({ workload: identity({ name: `w-${i}` }), changes: [{ name: 'guardrails.minCPU', after: { value: '50m', source: { type: 'policy', name: 'p' } } }] }));
    const t = text(<PolicyPreview preview={{ matching: 500, changed: 450, items }} />);
    expect(t).toContain('450 workloads would get other settings.');
    expect(t).toContain('applies to 500 workloads');
    expect(t).toContain('Lowest CPU request: not set → to 50m');
    expect(t).toContain('Show 180 more');
    expect(t).toContain('250 more workloads would change too');
  });

  test('nothing', () => {
    expect(text(<PolicyPreview preview={{ matching: 0, changed: 0, items: [] }} />)).toContain('No workload changes.');
  });

  test('somebody else was faster', () => {
    const noop = () => {};
    const change = [{ name: 'priority', label: 'Priority', before: '1', after: '2' }];
    expect(text(<ChangedMeanwhile what="policy" current={policy('p')} changes={change} onKeep={noop} onDiscard={noop} />)).toMatch(/changed by API key platform.*Nothing was saved.*Priority: 1 → 2.*Keep my values/);
    expect(text(<ChangedMeanwhile what="policy" changes={[]} onKeep={noop} onDiscard={noop} />)).toMatch(/was deleted after you opened it.*Create it again/);
  });
});

describe('a workload', () => {
  const ref = { cluster: 'example-east', namespace: 'apps', kind: 'Deployment', name: 'example-api', component: undefined };
  const card = (part: 'writes' | 'settings', settings: Schemas['EffectiveSettings'] | Error, { info = ADMIN, data = [] }: { info?: Schemas['ServerInfo']; data?: Data } = {}) =>
    html(<WorkloadSettings workload={ref} part={part} />, { info, data: [[['effective-settings', ref], settings], [['changes-waiting', ref], []], [['override', ref], null], ...data] });
  const blocked = (...blockedBy: Schemas['EffectiveSettings']['writes']['blockedBy']) => effectiveSettings({ writes: { enabled: false, applyWith: 'pullRequest', blockedBy } });

  test('says why it gets no pull request', () => {
    const t = strip(
      card(
        'writes',
        blocked(
          { code: 'optedOut', message: 'm', source: { type: 'workload' } },
          { code: 'recommendOnly', message: 'm', source: { type: 'policy', name: 'careful-team' } },
          { code: 'noFile', message: 'm' },
          { code: 'fromTheFuture', message: 'The moon is wrong.' },
        ),
      ),
    );
    expect(t).toContain('Sartor opens no pull requests for this workload.');
    expect(t).toContain('An annotation turns Sartor off');
    expect(t).toContain('The policy careful-team only allows recommendations.');
    expect(t).toContain('Name the file in the override');
    expect(t).toContain('The moon is wrong.');
  });

  test('every documented reason has words', () => {
    for (const code of ['optedOut', 'paused', 'recommendOnly', 'guardrailConflict', 'noFile', 'writesDisabled', 'ignored', 'clusterUnavailable', 'controllerRunning', 'noTailoring'])
      expect(strip(card('writes', blocked({ code, message: 'only the message' })))).not.toMatch(/pull requests for this workload\. only the message/);
  });

  test('a workload without a Tailoring: nothing is written, whatever else is solved', () => {
    const settings = { ...blocked({ code: 'noFile', message: 'm' }, { code: 'noTailoring', message: 'The server only analyzes others' }), tailoring: undefined };
    const t = strip(card('writes', settings));
    expect(t).toMatch(/doesn't analyze this workload: it has no Tailoring, and no policy applies to it.*Create a policy or a Tailoring.*which file in Git/);
    expect(t).not.toContain('Name the file in the override');
    expect(t).not.toContain('only analyzes others');
  });

  test('a change that waits', () => {
    const waiting = change({ phase: 'proposed', number: undefined, url: undefined, state: undefined, waitingFor: { code: 'gitRateLimit', message: 'The rate limit is used up.' } });
    const t = strip(card('writes', effectiveSettings(), { data: [[['changes-waiting', ref], [waiting]]] }));
    expect(t).toContain('A change is ready but has no pull request yet. The Git provider limits the requests: The rate limit is used up.');
    expect(strip(card('writes', effectiveSettings({ writes: { enabled: false, applyWith: 'pullRequest', blockedBy: [{ code: 'recommendOnly', message: 'The policy team only allows recommendations', source: { type: 'policy', name: 'team' } }] } }), { data: [[['changes-waiting', ref], [waiting]]] }))).toMatch(/^(?!.*A change is ready)(?!.*recommendations.*allows recommendations).*The policy team only allows recommendations\./);
  });

  test('says how far one change moves a value, also when that is the default', () => {
    const limited = effectiveSettings({ guardrails: [{ name: 'maxChangePercent', value: 50, source: { type: 'default' }, overrode: [] }] });
    expect(strip(card('writes', limited))).toContain('Each moves a value by at most 50%, so a bigger change takes several.');
    expect(strip(card('writes', limited))).toContain('Raises after an OOM kill or with heavy throttling go all the way at once.');
    expect(strip(card('writes', effectiveSettings()))).not.toContain('at most');
    const chosen = (value: number) => effectiveSettings({ guardrails: [{ name: 'maxChangePercent', value, source: { type: 'fitProfile', name: 'web' }, overrode: [] }] });
    expect(strip(card('writes', chosen(12.5)))).toMatch(/at most 12\.5%(?!.*all the way at once)/);
    expect(strip(card('settings', chosen(12.5)))).toContain('Largest change at once 12.5% Fit Profile web Nothing');
    expect(strip(card('writes', chosen(200)))).not.toContain('at most');
    expect(strip(card('settings', chosen(200)))).toContain('Largest change at once No limit Fit Profile web Nothing');
    expect(strip(card('writes', chosen(0)))).not.toContain('at most');
  });

  test('says which recommendations the next pull request only gets closer to', () => {
    const limits = (value: number, type: string) => [{ name: 'maxChangePercent', value, source: { type }, overrode: [] }];
    const container = (from: number, to: number) => [{ name: 'app', current: { cpuRequest: from, memoryRequest: GIB }, recommended: { cpuRequest: to, memoryRequest: GIB }, p95: {}, p99: {} }];
    expect(beyondOneChange(limits(20, 'override'), container(0.2, 0.066))).toEqual(['CPU request of app (200m to 66m)']);
    expect(beyondOneChange(limits(20, 'override'), container(0.2, 0.16))).toEqual([]);
    expect(beyondOneChange(limits(100, 'override'), container(0.2, 0.066))).toEqual([]);
    const throttled = [{ name: 'app', throttledPercent: 40, noCPULimit: false }];
    expect(beyondOneChange(limits(50, 'default'), container(0.2, 0.8), throttled)).toEqual([]);
    expect(beyondOneChange(limits(50, 'policy'), container(0.2, 0.8), throttled)).toHaveLength(1);
    expect(beyondOneChange(limits(50, 'default'), container(0.2, 0.8))).toHaveLength(1);
  });

  test('each value with its source and what it overrode', () => {
    const settings = effectiveSettings({
      policies: [{ name: 'team', priority: 50 }],
      settings: [{ name: 'minChangePercent', value: 25, source: { type: 'override' }, overrode: [{ value: 10, source: { type: 'atelier', name: 'default' } }] }],
      guardrails: [
        { name: 'maxChangePercent', value: 50, source: { type: 'default' }, overrode: [] },
        { name: 'minCPU', value: '50m', source: { type: 'policy', name: 'team', preset: 'careful' }, overrode: [] },
      ],
    });
    const t = strip(card('settings', settings));
    expect(t).toContain('Largest change at once 50% Built-in default Nothing');
    expect(t).toContain('Smallest change 25% Override 10% from Atelier default');
    expect(t).toContain('Lowest CPU request 50m Policy team (preset careful) Nothing');
  });

  test('older servers show nothing instead of an error', () => {
    expect(card('writes', notHere)).toBe('');
    expect(card('settings', notHere)).toBe('');
    expect(strip(card('writes', new ProblemError('Boom', 500)))).toContain('Boom');
  });

  test('the override: a button for operators, the API call for viewers, nothing without a database', () => {
    const operator = serverInfo({ caller: { role: 'operator', authenticated: true } });
    expect(strip(card('settings', effectiveSettings(), { info: operator }))).toContain('Add an override');
    const viewer = strip(card('settings', effectiveSettings(), { info: VIEWER, data: [[['override', ref], override({ reason: 'Load test', paused: true })]] }));
    expect(viewer).toContain('Load test');
    expect(viewer).toContain('If-Match: "7"');
    expect(viewer).not.toContain('Edit');
    expect(strip(card('settings', effectiveSettings(), { info: NO_DATABASE }))).not.toContain('override.');
  });

  test('the list of overrides', () => {
    const list = (...items: object[]) => text(<Overrides />, { data: [[['overrides', []], pages(...items)]] });
    expect(list()).toContain('No overrides');
    expect(list(override({ paused: true, settings: { cooldownPeriod: '30d' } }))).toMatch(/apps\/example-api.*Paused Time between changes: 30 days.*None given/);
  });
});

describe('Changes', () => {
  const list = (items: object[], url = '/changes', phases = ['all']) => text(<Changes />, { url, data: [[['changes-all', { clusters: [], namespace: '', phases }], pages(...items)]] });

  test('with and without a pull request, and a phase from a newer server', () => {
    expect(list([])).toContain('No changes yet');
    const t = list([change(), change({ id: 'chg_2', phase: 'awaitingApproval' as never })]);
    expect(t).toMatch(/apps\/example-api.*Open.*PR #12/);
    expect(t).toContain('awaitingApproval');
    const waiting = change({ phase: 'proposed', number: undefined, url: undefined, state: undefined });
    expect(list([waiting], '/changes?phase=waiting', ['proposed'])).toMatch(/Waiting.*None yet/);
  });

  test('how many match, in which phases, and since when', () => {
    const page = (url: string, filters: object, answer: object) => text(<Changes />, { url, data: [[['changes-all', { clusters: [], namespace: '', ...filters }], { pages: [{ items: [change()], ...answer }], pageParams: [undefined] }]] });
    expect(page('/changes', { phases: ['all'] }, { total: 1204, phases: { merged: 1200, opened: 3, paused: 1 } })).toContain('1,204 changes: 3 open, 1,200 merged, 1 paused');
    expect(page('/changes?phase=open&days=30', { phases: ['opened'], since: sinceDay('30') }, { total: 3, phases: { opened: 3 } })).toContain('3 changes');
  });

  test('what a change waits for', () => {
    const waiting = (code: string) => list([change({ phase: 'proposed', number: undefined, url: undefined, state: undefined, waitingFor: { code, message: 'Merge !7 first' } })]);
    expect(waiting('controllerPullRequest')).toContain('A pull request of the controller is still open');
    expect(waiting('somethingNew')).toContain('Merge !7 first');
  });

  test('one change with what happened, also without a Tailoring', () => {
    const detail = { ...change({ phase: 'merged', state: 'merged' }), events: [{ time: '2026-01-02T10:00:00Z', phase: 'opened', actor: { kind: 'server', name: 'sartor' } }, { time: '2026-01-02T11:00:00Z', phase: 'merged', actor: { kind: 'user', name: 'reviewer' }, message: 'Looks good' }] };
    const page = (value: unknown) => text(<ChangeDetail />, { url: '/changes/chg_1', path: '/changes/:change', data: [[['change', 'chg_1'], value]] });
    expect(page(detail)).toMatch(/PR #12.*CPU request.*Open.*by sartor.*Merged.*by reviewer Looks good/);
    expect(page({ ...detail, events: [] })).toContain('Nothing was recorded');
    const closed = page({ ...detail, phase: 'closed', state: 'closed', events: [detail.events[0]] });
    expect(closed).toContain('Closed: The pull request was closed without merging it');
    expect(closed).not.toContain('The pull request is open');
    const at = (hour: number, phase: string) => ({ time: `2026-01-02T${hour}:00:00Z`, phase, actor: { kind: 'system', name: 'sartor' } });
    const known = page({ ...detail, phase: 'closed', state: 'closed', events: [detail.events[0], at(11, 'closed')] });
    expect(known).toMatch(/Closed.*noticed by sartor The pull request was closed without merging it/);
    expect(known).not.toContain('Closed: ');
    const again = page({ ...detail, phase: 'opened', state: 'open', events: [detail.events[0], at(11, 'closed'), at(12, 'opened')] });
    expect(again).toMatch(/Open.*by sartor.*Closed.*noticed by sartor.*Open.*noticed by sartor The pull request was opened again/);
    expect(page({ ...detail, phase: 'closed', state: 'closed', events: [detail.events[0], at(11, 'closed'), at(12, 'opened')] })).toContain('Closed: ');
    expect(page(new ProblemError('x', 404, 'not_found'))).toMatch(/There is no such change.*may have been removed.*already open, look for that one in the list/);
    // Servers before the phases have no such endpoint, and answer as for any unknown path.
    expect(page(new ProblemError('There is nothing at this path', 404, 'not_found'))).toMatch(/can't show a single change.*newer version/);
  });
});

test('the settings without an Atelier lead to the first start', () => {
  expect(text(<Settings />, { data: [[['settings'], new ProblemError('no', 404, 'atelier_not_found')]] })).toMatch(/There is no Atelier yet.*Set up Sartor/);
});

describe('adding a cluster', () => {
  const registration = (tokenExpiresAt: string, servers = ['https://sartor.example.com']): Schemas['ClusterRegistration'] => ({ cluster: 'example-north', token: 'secret-token', tokenExpiresAt, caHash: 'sha256:abc', servers, commands: [{ description: 'Install the agent.', command: 'helm install secret-token' }] });
  const later = new Date(Date.now() + 3_600_000).toISOString();

  test('needs an admin for all clusters, and a server that takes agents', () => {
    expect(text(<NewCluster />)).toMatch(/1\. Name the cluster.*2\. Install the agent.*3\. Check the connection/);
    expect(text(<NewCluster />, { info: VIEWER })).toContain("Clusters can't be added here");
    expect(text(<NewCluster />, { info: serverInfo({ caller: { role: 'admin', authenticated: true, clusters: ['example-west'] } }) })).toContain("can't be added here");
    expect(text(<NewCluster />, { info: serverInfo({ ...ADMIN, missing: [{ feature: 'agents', reason: 'x' }] }) })).toContain("Agents can't connect");
  });

  test('a new token', () => {
    const page = (info: Schemas['ServerInfo']) => text(<NewBootstrapToken />, { info, url: '/clusters/example-west/bootstrap-token', path: '/clusters/:cluster/bootstrap-token' });
    expect(page(ADMIN)).toMatch(/Lets the agent of example-west connect again.*1\. Create a token/);
    expect(page(VIEWER)).toContain("Tokens can't be created here");
  });

  test('the token with the commands, until it expires', () => {
    const t = text(<RegistrationResult first={2} registration={registration(later)} />);
    expect(t).toMatch(/2\. Install the agent in example-north.*shown only once.*Install the agent\. helm install secret-token.*3\. Check the connection Waiting for the agent/);
    expect(text(<RegistrationResult first={2} registration={registration(later, [])} />)).toContain("doesn't know its own address");
    const old = text(<RegistrationResult first={2} registration={registration('2020-01-01T00:00:00Z')} onAnother={() => {}} />);
    expect(old).toMatch(/expired.*Get another token/);
    expect(old).not.toContain('secret-token');
  });

  test('the token stays until the agent has used it', () => {
    const show = (over: Parameters<typeof agent>[1], state: Schemas['AgentState'] = 'connected') =>
      text(<RegistrationResult first={2} registration={registration(later)} />, { data: [[['clusters'], { items: [cluster('example-north', { agent: agent(state, over) })] }]] });
    // Only the time of the last connection tells an agent that was here before from one that used the token.
    expect(show({ connectedAt: '2026-01-05T12:00:00Z' })).toContain('secret-token');
    expect(show({ tokenExpiresAt: later }, 'waiting')).toContain('Waiting for the agent');
    expect(show({ version: '0.1.0' }, 'tooOld')).toMatch(/Needs you.*refuses this agent.*Failed/);
  });
});
