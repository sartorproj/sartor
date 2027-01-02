import { describe, expect, test } from 'bun:test';
import type { ReactNode } from 'react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { renderToStaticMarkup } from 'react-dom/server';
import { MemoryRouter, Route, Routes } from 'react-router';
import { ServerProvider } from '@/components/ServerProvider';
import { when } from '@/lib/format';
import type { Schemas } from '@/lib/v2/client';
import { handle } from '@/mocks/handle';
import type { ScenarioName } from '@/mocks/scenarios';
import { applyingItems } from './attention';
import ChangeDetail from './ChangeDetail';
import WithoutGit from './WithoutGit';

const NOW = Date.parse('2026-12-30T14:00:00Z');
const get = (path: string, scenario: ScenarioName) => handle({ method: 'GET', url: `/api/v2${path}` }, scenario, NOW).json();

async function show(node: ReactNode, scenario: ScenarioName, { url = '/', path = '*', change, detail, applying }: { url?: string; path?: string; change?: string; detail?: Schemas['ChangeDetail']; applying?: Schemas['Applying'][] } = {}) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, retryOnMount: false } } });
  client.setQueryData(['v2', 'server-info'], await get('/server-info', scenario));
  client.setQueryData(['v2', 'clusters'], await get('/clusters', scenario));
  for (const a of applying ?? (await Promise.all(['prod-east', 'staging'].map((c) => get(`/clusters/${c}/applying`, scenario))))) client.setQueryData(['v2', 'applying', a.cluster], a);
  if (change) client.setQueryData(['v2', 'change', change], detail ?? await get(`/changes/${change}`, scenario));
  const html = renderToStaticMarkup(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[url]}>
        <ServerProvider>
          <Routes>
            <Route path={path} element={node} />
          </Routes>
        </ServerProvider>
      </MemoryRouter>
    </QueryClientProvider>,
  );
  return { html, text: html.replace(/<[^>]+>/g, ' ').replace(/&#x27;/g, "'").replace(/&quot;/g, '"').replace(/\s+/g, ' ') };
}

const detail = (id: string, scenario: ScenarioName = 'applying') => show(<ChangeDetail />, scenario, { url: `/changes/${id}`, path: '/changes/:change', change: id });
const agents = (): Promise<Schemas['Applying'][]> => Promise.all(['prod-east', 'staging'].map((c) => get(`/clusters/${c}/applying`, 'applying')));
const labels = (html: string) => [...html.matchAll(/aria-label="([^"]+)"/g)].map((m) => m[1]);

describe('the page of the changes without Git', () => {
  test('shows each namespace with its state and changes', async () => {
    const { text } = await show(<WithoutGit />, 'applying');
    expect(text).toContain("4 workloads have values that aren't in Git. The changes are held up in 4 namespaces.");
    expect(text).toMatch(/shop On .*cart.*Trying one pod.*catalog.*Waiting for new pods/);
    expect(text).toContain('payments Paused by the agent');
    expect(text).toMatch(/platform Stopped .*Sam Rivera.*Sign-in is slow since yesterday\./);
    expect(text).toMatch(/media Stopped in the cluster .*kubectl patch appliedresources applied -n media/);
    expect(text).toMatch(/All changes in this cluster are paused\. .*The agent wasn't told yet/);
  });

  test('undoes one change at a time, never those of a namespace or cluster', async () => {
    const { html } = await show(<WithoutGit />, 'applying');
    const undo = labels(html).filter((l) => /undo/i.test(l));
    expect(undo).toEqual(['cart', 'catalog', 'pricing-worker'].map((w) => `Undo the change of shop/${w}`).concat('Undo the change of payments/ledger', 'Undo the change of payments/fraud-scoring', 'Undo the change of shop/checkout-api'));
    expect(labels(html)).toContain('Stop in all of prod-east');
  });

  test('a stop can be neither paused nor stopped again, and one from the cluster not ended here', async () => {
    const all = labels((await show(<WithoutGit />, 'applying')).html);
    const of = (namespace: string) => all.filter((l) => l.endsWith(` in ${namespace}, prod-east`));
    expect(of('shop')).toEqual(['Changes in shop, prod-east', 'Pause in shop, prod-east', 'Stop in shop, prod-east']);
    expect(of('payments')).toEqual(['Changes in payments, prod-east', 'Go on in payments, prod-east', 'Stop in payments, prod-east']);
    expect(of('platform')).toEqual(['Changes in platform, prod-east', 'Go on in platform, prod-east']);
    expect(of('media')).toEqual([]);
  });

  test('a viewer sees all of it and no buttons', async () => {
    const { html, text } = await show(<WithoutGit />, 'applying-viewer');
    expect(text).toContain('payments Paused by the agent');
    expect(labels(html).filter((l) => /^(Undo|Pause|Stop|Go on) /.test(l))).toEqual([]);
  });

  test('a namespace can be stopped while the agent still has to go on', async () => {
    const applying = (await agents()).map((a) => ({ ...a, brakes: [], namespaces: a.namespaces.map((n) => ({ ...n, stopped: n.name === 'shop', stoppedInCluster: false, paused: true, pausedByAgent: false })) }));
    const { html, text } = await show(<WithoutGit />, 'applying', { applying });
    expect(text).toMatch(/shop Goes on soon Pause Stop/);
    expect(labels(html)).toEqual(expect.arrayContaining(['Stop in shop, prod-east', 'Stop in platform, prod-east', 'Pause in platform, prod-east']));
    expect(labels(html).filter((l) => l.startsWith('Go on'))).toEqual([]);
  });

  test('ending the pause of a namespace changes nothing while the whole cluster is stopped', async () => {
    const [prod] = await agents();
    const by = { kind: 'person', name: 'Alex' } as const;
    const at = '2026-12-30T13:00:00Z';
    const applying = [{ ...prod, brakes: [{ id: 'brk_3', level: 'stop', by, at, sentAt: at }, { id: 'brk_4', namespace: 'shop', level: 'pause', by, at, sentAt: at }] satisfies Schemas['Brake'][], namespaces: prod.namespaces.map((n) => ({ ...n, stopped: true, stoppedInCluster: false })) }];
    const { text } = await show(<WithoutGit />, 'applying', { applying });
    expect(text).toMatch(/shop Stopped .*It is for the whole cluster, so it ends above\. Until then, ending the pause of this namespace changes nothing\./);
    expect(text).toContain('New pods get the values of the workload until the changes go on.');
    expect(text).toContain('No workload has values without Git now.');
  });

  test('changes stay visible when the agent was started without the right to change pods', async () => {
    const applying = (await agents()).map((a) => ({ ...a, canApply: false }));
    const { html, text } = await show(<WithoutGit />, 'applying', { applying });
    expect(text.match(/The agent can't apply changes now/g)).toHaveLength(2);
    expect(text).toMatch(/catalog Deployment\. New pods get other values than the workload says/);
    expect(labels(html)).toContain('Undo the change of shop/catalog');
    expect(applyingItems(applying).filter((i) => i.id.startsWith('cannot-apply/')).map((i) => i.title)).toEqual(["The agent of prod-east can't apply changes now", "The agent of staging can't apply changes now"]);
  });

  test('says when no agent can, and when nothing was changed yet', async () => {
    expect((await show(<WithoutGit />, 'full')).text).toContain('No agent applies changes here It is off by default.');
    const applying = ['prod-east', 'staging'].map((cluster): Schemas['Applying'] => ({ cluster, canApply: cluster === 'staging', brakes: [], namespaces: [] }));
    const { text } = await show(<WithoutGit />, 'applying', { applying });
    expect(text).toMatch(/prod-east.*The agent can't apply changes now.*Nothing was changed yet/);
    expect(text.match(/The agent can't apply changes now/g)).toHaveLength(1);
  });
});

describe('the page of one change', () => {
  test('says how far it is, why pods are left out, and that Git differs', async () => {
    const { text } = await detail('chg_2');
    expect(text).toContain('Applied by The agent, without Git');
    expect(text).toContain('3 of 7 pods have the values');
    expect(text).toMatch(/The agent can't see how full the nodes are\. .*Running pods are not raised/);
    expect(text).toMatch(/The cluster differs from Git.*Open a pull request/);
    expect(text).not.toMatch(/merged/i);
  });

  test('an automatic change says so, and has its pull request', async () => {
    const id = ((await get('/changes?limit=100', 'applying')) as { items: Schemas['Change'][] }).items.find((c) => c.applied?.automatic)!.id;
    const change: Schemas['ChangeDetail'] = await get(`/changes/${id}`, 'applying');
    const page = async (inGit?: Schemas['AppliedInGit']) =>
      (await show(<ChangeDetail />, 'applying', { url: `/changes/${id}`, path: '/changes/:change', change: id, detail: { ...change, applied: { ...change.applied!, inGit } } })).text;
    const opened = await page(change.applied!.inGit);
    expect(opened).toContain('Applied by The agent, without an approval');
    expect(opened).toMatch(/In the cluster .*Applied Automatic .*In Git: Sartor opened a pull request with the values\. .*Show the pull request/);
    expect(opened).not.toContain('The cluster differs from Git');
    const tryAt = '2026-12-30T14:10:00Z';
    expect(await page({ state: 'Waiting', message: 'the Git provider is busy', tryAt })).toContain(`did not work yet. the Git provider is busy. It tries again after ${when(tryAt)}.`);
    const asked = await page({ state: 'WaitingForApproval', change: 'chg_1', tryAt });
    expect(asked).toMatch(/waits for an approval\. .*Show what waits/);
    expect(asked).not.toContain('It tries again');
    expect(asked).not.toContain('The cluster differs from Git');
    expect(await page({ state: 'Opened', change: 'chg_1', message: "It couldn't be closed yet: the Git provider is busy", tryAt })).toContain(`It couldn't be closed yet: the Git provider is busy. It tries again after ${when(tryAt)}.`);
    expect(await page({ state: 'NotNeeded', message: 'Git has these values already' })).toContain('Sartor leaves it as it is. Git has these values already.');
    expect(await page({ state: 'SomethingNew' })).toContain('In Git: SomethingNew');
    expect(await page()).not.toContain('In Git:');
    const undone = await show(<ChangeDetail />, 'applying', {
      url: `/changes/${id}`, path: '/changes/:change', change: id, detail: { ...change, applied: { ...change.applied!, phase: 'Undone', inGit: { state: 'Waiting', tryAt } } },
    });
    expect(undone.text).not.toContain('In Git:');
  });

  test('while one pod is tried nothing differs from Git yet', async () => {
    const { text } = await detail('chg_1');
    expect(text).toContain('Undo');
    expect(text).not.toContain('The cluster differs from Git');
  });

  test('how many pods had the values when the agent last looked', async () => {
    const change: Schemas['ChangeDetail'] = await get('/changes/chg_2', 'applying');
    const since = '2026-12-30T13:50:00Z';
    const inPhase = (phase: string) =>
      show(<ChangeDetail />, 'applying', { url: '/changes/chg_2', path: '/changes/:change', change: 'chg_2', detail: { ...change, applied: { ...change.applied!, phase, since } } });
    const [done, waiting] = await Promise.all([inPhase('Done'), inPhase('Waiting')]);
    expect(done.text).toContain(`3 of 7 pods had the values on ${when(since)}`);
    expect(done.text).toContain(`What the agent saw on ${when(since)}:`);
    expect(waiting.text).toContain('3 of 7 pods have the values');
    expect(waiting.text).not.toContain('What the agent saw');
  });

  test('who undid it and why', async () => {
    const [bySartor, byPerson] = await Promise.all([detail('chg_4'), detail('chg_11')]);
    expect(bySartor.text).toMatch(/Sartor undid it, asked on .*More OOM kills than before.*don't lose any/);
    expect(byPerson.text).toMatch(/Sam Rivera undoes it, asked on .*Sign-in is slow since yesterday\./);
    expect(byPerson.text).toMatch(/State Being undone .*The changes are stopped here, so the undo only begins when they go on/);
    expect(byPerson.html).not.toContain('</svg> Undo');
  });

  test('why an undo takes so long, and that it can be asked for again once Sartor stopped asking', async () => {
    const change: Schemas['ChangeDetail'] = await get('/changes/chg_2', 'applying');
    const withUndo = (undo: Partial<Schemas['ChangeUndo']>, phase = change.applied!.phase) => {
      const asked = { requestedAt: '2026-12-30T13:50:00Z', requestedBy: { kind: 'person', name: 'Sam Rivera' }, message: 'Slow since the change', onlyMore: false, ...undo } as Schemas['ChangeUndo'];
      return show(<ChangeDetail />, 'applying', { url: '/changes/chg_2', path: '/changes/:change', change: 'chg_2', detail: { ...change, applied: { ...change.applied!, phase, undo: asked } } });
    };
    const [repeated, gaveUp, done] = await Promise.all([withUndo({ error: 'the API server is busy' }), withUndo({ error: 'the API server is busy', sentAt: '2026-12-30T13:59:00Z' }), withUndo({ error: 'the API server is busy' }, 'Undone')]);
    expect(repeated.text).toContain("The agent didn't do it yet: the API server is busy. Sartor asks it again about every 30 seconds.");
    expect(repeated.html).not.toContain('</svg> Undo');
    expect(gaveUp.text).toContain("The agent didn't do it: the API server is busy. Sartor doesn't ask it any more.");
    expect(gaveUp.html).toContain('</svg> Undo');
    expect(done.text).not.toContain('busy');
  });

  test('what is left after an undo by Sartor, what new pods get, and that it can be undone as well', async () => {
    const { html, text } = await detail('chg_4');
    expect(text).toMatch(/State Partly undone .*In the cluster .*Partly undone/);
    expect(text).toContain('New pods get: app: CPU request 4000m, Memory request 1536Mi.');
    expect(html).toContain('</svg> Undo');
    expect(text).toMatch(/The cluster differs from Git.*Open a pull request/);
  });

  test('while everything is stopped it neither says what new pods get nor offers a pull request', async () => {
    const prod: Schemas['Applying'] = await get('/clusters/prod-east/applying', 'applying');
    const brakes: Schemas['Brake'][] = [{ id: 'brk_3', level: 'stop', by: { kind: 'person', name: 'Alex' }, at: '2026-12-30T13:00:00Z', sentAt: '2026-12-30T13:00:00Z' }];
    const applying = [{ ...prod, brakes, namespaces: prod.namespaces.map((n) => ({ ...n, stopped: true })) }];
    for (const id of ['chg_2', 'chg_4']) {
      const { html, text } = await show(<ChangeDetail />, 'applying', { url: `/changes/${id}`, path: '/changes/:change', change: id, applying });
      expect(text).toMatch(/Stopped .*New pods start with the values of their workload\. .*Stopped by Alex/);
      expect(text).not.toMatch(/Open a pull request|New pods get:|new ones get them too/);
      expect(html).toContain('</svg> Undo');
    }
  });

  test('no number of pods for an undo that waits, and for a change that waits to begin', async () => {
    const prod: Schemas['Applying'] = await get('/clusters/prod-east/applying', 'applying');
    const change: Schemas['ChangeDetail'] = await get('/changes/chg_2', 'applying');
    const page = (applied: Partial<Schemas['ChangeApplied']>, n: Partial<Schemas['ApplyingNamespace']>) =>
      show(<ChangeDetail />, 'applying', { url: '/changes/chg_2', path: '/changes/:change', change: 'chg_2', detail: { ...change, applied: { ...change.applied!, ...applied } }, applying: [{ ...prod, namespaces: prod.namespaces.map((p) => ({ ...p, ...n })) }] });
    const undo: Schemas['ChangeUndo'] = { requestedAt: '2026-12-30T13:50:00Z', sentAt: '2026-12-30T13:50:01Z', requestedBy: { kind: 'person', name: 'Sam Rivera' }, message: '', onlyMore: false };
    const undoing = await page({ phase: 'Undoing', live: 3, wanted: 3, undo }, { stopped: true });
    expect(undoing.text).toMatch(/Being undone .*the undo only begins when they go on/);
    expect(undoing.text).not.toMatch(/of 3 pods|No pod runs/);
    const checking = await page({ phase: 'Checking', live: 0, wanted: 0 }, { paused: true });
    expect(checking.text).toContain('No pod was changed yet.');
    expect(checking.text).not.toMatch(/of 0 pods|No pod runs/);
  });

  test("an agent that can't apply changes any more: no pull request, which needs what new pods get now", async () => {
    const applying = (await agents()).map((a) => ({ ...a, canApply: false }));
    const { html, text } = await show(<ChangeDetail />, 'applying', { url: '/changes/chg_2', path: '/changes/:change', change: 'chg_2', applying });
    expect(text).toMatch(/The cluster differs from Git.*can be opened when the agent can apply changes again\./);
    expect(text).not.toContain('Open a pull request');
    expect(html).toContain('</svg> Undo');
  });

  test('less memory is not tried with one pod', async () => {
    expect((await detail('chg_1')).text).toContain("Less memory isn't tried first. Each pod gets it when it is replaced.");
    expect((await detail('chg_7')).text).toContain("Less memory isn't tried first.");
  });

  test('a viewer can neither undo it nor write it to Git', async () => {
    const { html } = await detail('chg_2', 'applying-viewer');
    expect(html).not.toContain('</svg> Undo');
    expect(html).not.toContain('Open a pull request');
  });

  test('a pull request has nothing of this', async () => {
    expect((await detail('chg_0')).text).not.toContain('In the cluster');
  });
});

describe('what needs attention', () => {
  test('pauses, stops and failures, each once', async () => {
    const items = applyingItems([await get('/clusters/prod-east/applying', 'applying'), await get('/clusters/staging/applying', 'applying')]);
    expect(items.map((i) => [i.id, i.tone])).toEqual([
      ['brake/prod-east/payments', 'bad'],
      ['brake/prod-east/platform', 'warn'],
      ['brake/prod-east/media', 'bad'],
      ['failed/chg_5', 'warn'],
      ['brake/staging', 'warn'],
    ]);
  });

  test('a stop that the agent refused comes first, and is not also called a stop', async () => {
    const prod: Schemas['Applying'] = await get('/clusters/prod-east/applying', 'applying');
    const brakes = [{ ...prod.brakes[0], error: 'no right to patch' }];
    const items = applyingItems([{ ...prod, brakes }]);
    expect(items[0]).toMatchObject({ id: 'brake-error/prod-east/platform', tone: 'bad', title: "The agent of prod-east didn't stop the changes in platform", text: 'no right to patch.' });
    expect(items.some((i) => i.id === 'brake/prod-east/platform')).toBe(false);
  });

  test('nothing when all is well', () => {
    expect(applyingItems([{ cluster: 'a', canApply: true, brakes: [], namespaces: [] }])).toEqual([]);
  });
});
