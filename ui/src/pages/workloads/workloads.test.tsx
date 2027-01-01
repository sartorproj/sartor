import { describe, expect, test } from 'bun:test';
import { renderToStaticMarkup } from 'react-dom/server';
import { MemoryRouter } from 'react-router';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { ServerContext, serverState } from '@/lib/server';
import type { Schemas } from '@/lib/v2/client';
import { scanOf, serverInfo, workload } from '@/lib/v2/testFixtures';
import { ATTENTION_STATES, workloadState } from '@/lib/workloadState';
import { workloadItems } from './attention';
import { filterOptions, localFilters, matchingPlaces, parseFollowedView, placesOf, rowsOf, serverFilters, sortFollowed } from './followedRows';
import Followed from './Followed';
import { fitProfileRef } from './view';

type Over = Partial<Schemas['Workload']>;

const page = (rows: Over[], url = '/', info = serverInfo(), over = {}) => {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  client.setQueryData(['v2', 'workloads', {}], scanOf(rows.map(workload), over));
  return renderToStaticMarkup(
    <QueryClientProvider client={client}>
      <ServerContext value={serverState(info)}>
        <MemoryRouter initialEntries={[url]}>
          <Followed />
        </MemoryRouter>
      </ServerContext>
    </QueryClientProvider>,
  );
};
const text = (html: string) => html.replace(/<[^>]+>/g, ' ').replace(/&#x27;/g, "'").replace(/\s+/g, ' ').trim();

const view = (query: string) => parseFollowedView(new URLSearchParams(query));
const names = (rows: Over[], query: string) => {
  const { sort, order, ...filters } = view(query);
  return sortFollowed(rowsOf(matchingPlaces(placesOf(rows.map(workload)), { ...filters })), sort, order).map((r) => r.places[0].workload.name);
};

const KILLED: Over = { signals: { oomKills: 3 } as never };
const FAILING: Over = { analyzed: { status: 'False', reason: 'NoData' } };
const NOT_READY: Over = { ready: { status: 'False', reason: 'TargetNotFound' } };
const SHORT: Over = { provisioning: 'underProvisioned' };

describe('workloadState', () => {
  test('is the most serious one, with why', () => {
    expect(workloadState(workload())).toMatchObject({ id: 'fine', tone: 'good' });
    expect(workloadState(workload({ ...KILLED, ...FAILING, ...SHORT, paused: true }))).toMatchObject({ id: 'memory', tone: 'bad', why: 'Killed 3 times for lack of memory in the analyzed time.' });
    expect(workloadState(workload({ signals: { oomKills: 3, oomKillsAtLeast: true } })).why).toStartWith('Killed at least 3 times for lack of memory');
    expect(workloadState(workload({ ...FAILING, ...SHORT })).id).toBe('failing');
    expect(workloadState(workload({ ...SHORT, paused: true })).id).toBe('short');
    expect(workloadState(workload({ autoscalerConflicts: 1 }))).toMatchObject({ id: 'conflict', why: "The recommendation and its autoscaler get in each other's way in 1 place." });
    expect(workloadState(workload({ paused: true })).id).toBe('paused');
    expect(workloadState(workload({ analyzed: undefined, lastAnalysis: undefined })).id).toBe('waiting');
  });

  test('a workload that is gone is only that, whatever its last analysis found', () => {
    const before = workloadState(workload({ targetFound: false, ...KILLED, ...FAILING }));
    expect(before).toMatchObject({ id: 'gone', tone: 'warn' });
    expect(before.why).toContain('not counted in the savings');
    expect(workloadState(workload({ targetFound: false, lastAnalysis: undefined })).why).toContain('never analyzed');
    const absent = (reason: string) => workloadState(workload({ targetFound: false, ready: { status: 'False', reason }, ...KILLED }));
    expect(absent('TargetNotFound').id).toBe('gone');
    expect(absent('TargetHasNoPods')).toMatchObject({ id: 'noPods', tone: 'neutral', why: 'It has no pods now, for example because it is scaled to zero. The recommendation is from before and not counted in the savings.' });
    expect(absent('TargetNotReported')).toMatchObject({ id: 'failing', tone: 'warn' });
    expect(absent('TargetNotReported').why).toStartWith("The metrics don't have it.");
    expect(ATTENTION_STATES).not.toContain('noPods');
    // Not looked at yet, or there again.
    for (const targetFound of [undefined, true]) expect(workloadState(workload({ targetFound })).id).toBe('fine');
  });

  test('a reason that this UI does not know stays as it is', () => {
    for (const reason of ['SomethingNew', 'constructor']) expect(workloadState(workload({ ready: { status: 'False', reason } })).why).toContain(reason);
  });
});

describe('the followed workloads', () => {
  test('one row for a workload, with its clusters and the worst state', () => {
    const [row, ...rest] = rowsOf(placesOf([workload({ cluster: 'west', ...KILLED }), workload({ cluster: 'east' }), workload({ cluster: 'north' })]));
    expect(rest).toHaveLength(0);
    expect(row.places.map((p) => p.workload.cluster)).toEqual(['east', 'north', 'west']);
    expect(row).toMatchObject({ state: { id: 'memory' }, inState: 1, cpu: { requested: 6, recommended: 3 } });
  });

  test('another kind, API group, component or namespace is another workload', () => {
    expect(rowsOf(placesOf([workload(), workload({ kind: 'StatefulSet' }), workload({ group: 'example.com' }), workload({ component: 'worker' }), workload({ namespace: 'data' })]))).toHaveLength(5);
  });

  test('what is left out of the savings is not in the amounts', () => {
    const [row] = rowsOf(placesOf([workload({ savings: { included: false, excludedReason: 'noReplicas' } })]));
    expect([row.cpu, row.memory, row.perMonth]).toEqual([undefined, undefined, undefined]);
  });

  test('the filters of before still work', () => {
    const rows: Over[] = [
      { name: 'a', ...SHORT, kind: 'CronJob' },
      { name: 'b', managedBy: 'Policy', pullRequest: { state: 'open', number: 12, url: 'https://github.com/example/platform/pull/12' } } as Over,
      { name: 'c', namespace: 'data', ...KILLED },
    ];
    expect(names(rows, '')).toEqual(['a', 'b', 'c']);
    expect(names(rows, 'search=DATA')).toEqual(['c']);
    expect(names(rows, 'search=%2312')).toEqual(['b']);
    expect(names(rows, 'search=c+data')).toEqual(['c']);
    expect(names(rows, 'namespace=data')).toEqual(['c']);
    expect(names(rows, 'state=attention')).toEqual(['a', 'c']);
    expect(names(rows, 'state=memory')).toEqual(['c']);
    expect(names(rows, 'kind=CronJob')).toEqual(['a']);
    expect(names(rows, 'change=open')).toEqual(['b']);
    expect(names(rows, 'change=none&namespace=apps')).toEqual(['a']);
    expect(names(rows, 'sort=state')).toEqual(['c', 'a', 'b']);
    expect(names(rows, 'sort=__proto__&order=sideways')).toEqual(['a', 'b', 'c']);
  });

  test('the autoscaler and what can be converted', () => {
    const convertible = { targets: [{ state: 'convertible' }] } as never;
    const rows: Over[] = [{ name: 'a', autoscalers: ['HPA', 'VPA'], autoscaling: convertible }, { name: 'b', autoscalers: ['KEDA'] }, { name: 'c', autoscalers: [] }, { name: 'd', autoscalers: ['Other'] }];
    expect(names(rows, 'autoscalerKind=HPA')).toEqual(['a']);
    expect(names(rows, 'autoscalerKind=VPA')).toEqual(['a']);
    expect(names(rows, 'autoscalerKind=none')).toEqual(['c']);
    expect(names(rows, 'autoscalerKind=Other')).toEqual(['d']);
    expect(names(rows, 'autoscalerKind=HPA&convertible=true')).toEqual(['a']);
    expect(filterOptions(placesOf(rows.map(workload)), view('')).autoscalerKind.map((o) => o.label)).toEqual(['HPA (1)', 'KEDA (1)', 'None found (1)', 'Other (1)', 'VPA (1)']);
  });

  test('of more workloads than are listed, the server filters what it can', () => {
    expect(serverFilters(view('autoscalerKind=KEDA&convertible=true&namespace=data&state=memory'))).toEqual({ namespaces: ['data'], autoscalers: ['KEDA'], convertible: true });
    expect(serverFilters(view('autoscalerKind=Other'))).toMatchObject({ autoscalers: [], convertible: undefined });
    expect(localFilters(view('autoscalerKind=KEDA&convertible=true&namespace=data&state=memory'))).toEqual(['State']);
    expect(localFilters(view('autoscalerKind=Other'))).toEqual(['Autoscaler']);
    const options = filterOptions(placesOf([workload({ autoscalers: ['HPA'] })]), view(''), true);
    expect(options.autoscalerKind.map((o) => o.label)).toEqual(['HPA', 'KEDA', 'VPA', 'None found']);
    expect(options.convertible.map((o) => o.label)).toEqual(['Can be converted']);
  });

  test('without an amount a row is last in both directions', () => {
    const rows: Over[] = [{ name: 'a', savings: { included: false } }, { name: 'b' }];
    for (const order of ['asc', 'desc']) expect(names(rows, `sort=cpu&order=${order}`)).toEqual(['b', 'a']);
  });

  test('a filter from the address stays in its list', () => {
    const options = filterOptions(placesOf([workload()]), view('namespace=gone'));
    expect(options.namespace).toEqual([{ value: 'apps', label: 'apps (1)' }, { value: 'gone', label: 'gone (0)' }]);
  });
});

describe('the page', () => {
  test('says how many need attention', () => {
    expect(text(page([{}, { name: 'b', ...KILLED }]))).toContain('Sartor follows 2 workloads. 1 needs attention: 1 runs out of memory');
    expect(text(page([{}]))).toContain('Sartor follows 1 workload. None needs attention.');
  });

  test('a filter that hides all is not an empty installation', () => {
    expect(text(page([{}], '/?search=zzz'))).toMatch(/No workload matches.*1 workload is hidden by the filters\. Clear filters/);
    expect(text(page([]))).toContain('Sartor follows no workload yet');
  });

  test('offers the first step to those who may take it', () => {
    expect(text(page([]))).toContain('Someone with an admin key can choose workloads');
    expect(page([], '/', serverInfo({ caller: { role: 'admin', authenticated: true } }))).toContain('href="/new-policy"');
    // Nobody can write a policy on a server without API keys.
    expect(page([], '/', serverInfo({ caller: { role: 'admin', authenticated: false } }))).toContain('href="/generator"');
  });

  test('says when the server has more than it listed', () => {
    expect(text(page([{}], '/', serverInfo(), { truncated: true, total: 20_000 }))).toContain('Only 1 of 20,000 workloads are listed');
    const filtered = text(page([{}], '/?state=fine', serverInfo(), { truncated: true, total: 20_000 }));
    expect(filtered).toContain('Sartor follows 20,000 workloads.');
    expect(filtered).toContain('State only covers those. The search and the filters for the namespace, the autoscaler and the scaling target cover all.');
  });

  test('thousands of workloads stay short', () => {
    const html = page(Array.from({ length: 5000 }, (_, i) => ({ name: `example-${i}` })));
    expect(html.match(/Show details of/g)).toHaveLength(100);
    expect(text(html)).toContain('Show 100 more of 4,900');
  });

  test('a link to a change only to web addresses', () => {
    const url = 'https://gitlab.example.com/group/project/-/merge_requests/7';
    const html = page([{ pullRequest: { provider: 'gitlab', state: 'merged', number: 7, url } }]);
    expect(html).toContain('MR !7');
    expect(html).toContain(`href="${url}"`);
    for (const bad of ['javascript:alert(1)', '', undefined]) {
      const unsafe = page([{ pullRequest: { number: 7, url: bad } }]);
      expect(unsafe).toContain('PR #7');
      expect(unsafe).not.toContain('javascript:');
    }
  });

  test('text of the cluster is shown as text', () => {
    expect(page([{ name: '<img src=x>' }])).not.toContain('<img');
  });
});

describe('what needs a person', () => {
  test('one line for a workload, also in several clusters', () => {
    const [one, ...rest] = workloadItems([workload(KILLED)]);
    expect(rest).toHaveLength(0);
    expect(one).toMatchObject({ tone: 'bad', title: 'example-api runs out of memory', action: { to: '/clusters/example-east/namespaces/apps/workloads/Deployment/example-api' } });
    const [both] = workloadItems([workload(KILLED), workload({ ...KILLED, cluster: 'west' })]);
    expect(both).toMatchObject({ text: 'example-east and west, apps. In 2 clusters.', action: { to: '/workloads?state=memory&search=example-api' } });
  });

  test('many with the same problem are one line that leads to them', () => {
    const items = workloadItems([...Array.from({ length: 40 }, (_, i) => workload({ name: `example-${i}`, ...FAILING })), workload({ name: 'b', ...NOT_READY })]);
    expect(items.map((i) => i.title)).toEqual(["40 workloads can't be analyzed", "b isn't ready"]);
    expect(items[0].action.to).toBe('/workloads?state=failing');
    expect(items[0].text).toBe('example-0, example-1, example-2, and 37 more.');
  });

  test('Home, Workloads and the clusters count the same', () => {
    const rows = [
      ...['east', 'west'].flatMap((cluster) => ['a', 'b', 'c'].map((name) => ({ cluster, name, ...FAILING }))),
      { name: 'd', targetFound: false },
      { name: 'e', ...SHORT },
      { name: 'f', autoscalerConflicts: 1 },
      { name: 'g' },
    ].map((over) => workload(over));
    expect(workloadItems(rows).map((i) => i.title)).toEqual(['d is no longer in the cluster', "6 workloads can't be analyzed", 'e requests too little', 'f has an autoscaler conflict']);
    expect(text(page(rows))).toContain("9 need attention: 1 is no longer in the cluster , 6 can't be analyzed , 1 requests too little , 1 has an autoscaler conflict");
    expect(filterOptions(placesOf(rows), view('')).state.map((o) => o.label).slice(0, 2)).toEqual(['Needs attention (9)', 'Not in the cluster (1)']);
  });

  test('what is fine or paused waits for nobody', () => {
    expect(workloadItems([workload(), workload({ name: 'c', paused: true })])).toEqual([]);
  });
});

test('a FitProfile is read from the cluster of the Tailoring', () => {
  const detail = (over: Partial<Schemas['WorkloadDetail']>) => ({ ...workload(), cluster: 'east', fitProfile: 'balanced', fitProfileNamespace: 'apps', ...over }) as Schemas['WorkloadDetail'];
  const tailoring = { cluster: 'west', namespace: 'apps', name: 'example-api' };
  expect(fitProfileRef(detail({ tailoring }))).toEqual({ cluster: 'west', namespace: 'apps', name: 'balanced' });
  expect(fitProfileRef(detail({ tailoring: { ...tailoring, cluster: '' } }))).toMatchObject({ cluster: 'east' });
  expect(fitProfileRef(detail({ tailoring: undefined }))).toMatchObject({ cluster: 'east' });
  expect(fitProfileRef(detail({ tailoring, fitProfileFound: false }))).toBeUndefined();
});
