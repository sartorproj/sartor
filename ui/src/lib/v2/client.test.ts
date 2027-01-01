import { afterEach, describe, expect, test } from 'bun:test';
import { BadRequestError, EndpointUnavailableError } from '../api';
import { apiV2, MAX_WORKLOADS } from './api';
import { isFinal, isOutdated, isProblem, isUnavailable, ProblemError, retryUnlessFinal, unwrap, v2 } from './client';
import { policy, workload } from './testFixtures';

const original = globalThis.fetch;
afterEach(() => {
  globalThis.fetch = original;
});

let requests: URL[] = [];
function answer(respond: (url: URL) => Response | Promise<Response>) {
  requests = [];
  globalThis.fetch = (async (request: Request) => {
    const url = new URL(request.url);
    requests.push(url);
    return respond(url);
  }) as unknown as typeof fetch;
}
const problem = (status: number, code: string, extra: object = {}) =>
  new Response(JSON.stringify({ title: 'Problem', status, code, detail: `about ${code}`, ...extra }), { status, headers: { 'Content-Type': 'application/problem+json' } });
const failure = () => apiV2.getServerInfo().then(() => undefined, (e: unknown) => e as Error);

describe('errors of the API v2', () => {
  test('a plain 404 means a server without the API v2, one with a code an unknown object', async () => {
    answer(() => new Response('404 page not found', { status: 404 }));
    expect(await failure()).toBeInstanceOf(EndpointUnavailableError);
    answer(() => problem(404, 'not_found'));
    const error = await failure();
    expect(isProblem(error, 'not_found')).toBe(true);
    expect(error?.message).toBe('about not_found');
  });

  test('a server that is away, a proxy before it, and one that answers something else', async () => {
    answer(() => Promise.reject(new TypeError('Failed to fetch')));
    expect((await failure())?.message).toBe("The Sartor server can't be reached");
    answer(() => new Response('<html>502 Bad Gateway</html>', { status: 502 }));
    expect((await failure())?.message).toBe("The Sartor server can't be reached (status 502)");
    answer(() => new Response('<!doctype html>', { status: 200, headers: { 'Content-Type': 'text/html' } }));
    expect((await failure())?.message).toBe('The answer is not one of the Sartor API');
    answer(() => new Response(null, { status: 200, headers: { 'Content-Length': '0' } }));
    expect((await failure())?.message).toBe('The server sent an empty answer');
  });

  test('a 400 says what is wrong, and the choices of an ambiguous name are kept', async () => {
    answer(() => problem(400, 'invalid_argument'));
    expect(await failure()).toBeInstanceOf(BadRequestError);
    answer(() => problem(400, 'ambiguous', { choices: ['a', 1, 'b'] }));
    expect(((await failure()) as ProblemError).choices).toEqual(['a', 'b']);
  });

  test('only errors that can go away are tried again', () => {
    for (const error of [new EndpointUnavailableError(), new BadRequestError('x'), new ProblemError('x', 401), new ProblemError('x', 403)]) {
      expect(isFinal(error)).toBe(true);
      expect(retryUnlessFinal(0, error)).toBe(false);
    }
    const away = new ProblemError('x', 503, 'database_unavailable');
    expect([0, 1, 2].map((n) => retryUnlessFinal(n, away))).toEqual([true, true, false]);
    expect(retryUnlessFinal(0, new Error('x'))).toBe(true);
  });

  test('unwrap returns the answer', async () => {
    answer(() => Response.json({ version: '1' }));
    expect(await unwrap(v2.GET('/server-info'))).toMatchObject({ version: '1' });
  });
});

describe('listWorkloads', () => {
  const list = (items: unknown[], over: object = {}) => Response.json({ items, total: items.length, totals: {}, ...over });

  test('reads all pages, and a workload that moved between them once', async () => {
    answer((url) =>
      url.searchParams.get('pageToken') === 'next'
        ? list([workload({ name: 'b' }), workload({ name: 'c' })], { total: 3 })
        : list([workload({ name: 'a' }), workload({ name: 'b' })], { total: 3, nextPageToken: 'next' }),
    );
    const scan = await apiV2.listWorkloads();
    expect(scan.items.map((w) => w.name)).toEqual(['a', 'b', 'c']);
    expect(scan.rows).toHaveLength(3);
    expect(scan).toMatchObject({ total: 3, truncated: false });
    expect(requests).toHaveLength(2);
    expect(requests[0].searchParams.get('pageSize')).toBe('1000');
  });

  test('stops at the maximum and says so', async () => {
    answer((url) => {
      const page = Number(url.searchParams.get('pageToken') ?? 0);
      return list([workload({ name: `a${page}` }), workload({ name: `b${page}` })], { total: 50, nextPageToken: String(page + 1) });
    });
    const scan = await apiV2.listWorkloads({}, 5);
    expect(scan.items).toHaveLength(5);
    expect(scan).toMatchObject({ total: 50, truncated: true });
    expect(MAX_WORKLOADS).toBe(10_000);
  });

  test('ends when a server repeats an empty page with a token', async () => {
    answer(() => list([], { nextPageToken: 'again' }));
    expect((await apiV2.listWorkloads()).items).toEqual([]);
    expect(requests).toHaveLength(1);
  });

  test('sends filters, and names with special characters', async () => {
    answer(() => list([]));
    await apiV2.listWorkloads({ clusters: ['a', 'b c'], search: ' x&y ' });
    expect(requests[0].searchParams.getAll('cluster')).toEqual(['a', 'b c']);
    expect(requests[0].searchParams.get('search')).toBe('x&y');
    answer(() => Response.json({ ok: true }));
    await apiV2.getWorkload({ cluster: 'eu/1', namespace: 'apps', group: 'postgresql.cnpg.io', kind: 'Cluster', name: 'db', component: 'hot' });
    expect(requests[0].pathname).toEndWith('/api/v2/clusters/eu%2F1/namespaces/apps/workloads/Cluster.postgresql.cnpg.io/db');
    expect(requests[0].searchParams.get('component')).toBe('hot');
  });
});

describe('discovery, settings and costs', () => {
  test('the discovery of several clusters, and its workloads in one read each', async () => {
    answer((url) =>
      url.pathname.endsWith('/discovery/workloads')
        ? Response.json({ items: [], total: 0, totals: {} })
        : Response.json({ items: [{ cluster: 'example-east', state: 'off' }, { cluster: 'example-west', state: 'ready' }] }),
    );
    const discovery = await apiV2.getDiscovery(['example-east', 'example-west']);
    expect(discovery.items.map((i) => i.cluster)).toEqual(['example-east', 'example-west']);
    expect(requests[0].searchParams.getAll('cluster')).toEqual(['example-east', 'example-west']);
    await apiV2.listDiscoveredWorkloads({ clusters: ['example-east'], search: ' api ' });
    expect(requests[1].pathname).toContain('/discovery/workloads');
    expect(requests[1].searchParams.get('search')).toBe('api');
    expect(requests[1].searchParams.get('cluster')).toBe('example-east');
    expect(requests[1].searchParams.get('pageSize')).toBe('1000');
  });

  test('a missing Atelier and a missing OpenCost keep their codes', async () => {
    answer(() => problem(404, 'atelier_not_found'));
    const settingsError = await apiV2.getSettings().then(
      () => undefined,
      (e: unknown) => e as Error,
    );
    expect(isProblem(settingsError, 'atelier_not_found')).toBe(true);
    answer(() => problem(404, 'opencost_not_found'));
    const costsError = await apiV2.getCosts('7d', 'namespace', ['apps']).then(
      () => undefined,
      (e: unknown) => e as Error,
    );
    expect(isProblem(costsError, 'opencost_not_found')).toBe(true);
    expect(requests[0].searchParams.get('window')).toBe('7d');
    expect(requests[0].searchParams.get('groupBy')).toBe('namespace');
    expect(requests[0].searchParams.get('namespace')).toBe('apps');
    answer(() => problem(403, 'forbidden'));
    const currentError = await apiV2.getCurrentCosts().then(
      () => undefined,
      (e: unknown) => e as Error,
    );
    expect(isProblem(currentError, 'forbidden')).toBe(true);
  });

  test('the fit profiles of clusters, one profile, and the strategies', async () => {
    answer(() => Response.json({ items: [] }));
    await apiV2.listFitProfiles(['example-east'], ['sartor']);
    expect(requests[0].pathname).toContain('/fit-profiles');
    expect(requests[0].searchParams.get('cluster')).toBe('example-east');
    expect(requests[0].searchParams.get('namespace')).toBe('sartor');
    await apiV2.getFitProfile('example-east', 'sartor', 'balanced');
    expect(requests[1].pathname).toContain('/clusters/example-east/namespaces/sartor/fit-profiles/balanced');
    await apiV2.listStrategies();
    expect(requests[2].pathname).toContain('/strategies');
    await apiV2.getStrategy('percentile');
    expect(requests[3].pathname).toContain('/strategies/percentile');
  });
});

describe('writing policies', () => {
  const sent: Request[] = [];
  const server = (respond: (request: Request) => Response) => {
    sent.length = 0;
    globalThis.fetch = (async (request: Request) => {
      sent.push(request.clone());
      return respond(request);
    }) as unknown as typeof fetch;
  };
  const input = { priority: 5, enabled: true };

  test('a change names the revision it is based on', async () => {
    server(() => Response.json(policy('p')));
    await apiV2.savePolicy('p', input, { revision: 3 });
    expect(sent.map((r) => [r.method, r.headers.get('If-Match')])).toEqual([['PUT', '"3"']]);
  });

  test('a new one never replaces another', async () => {
    server(() => Response.json(policy('p'), { status: 201 }));
    await apiV2.savePolicy('p', input);
    expect(sent.map((r) => [r.method, r.headers.get('If-None-Match'), r.headers.get('If-Match')])).toEqual([['PUT', '*', null]]);
    server(() => problem(412, 'revision_mismatch'));
    const error = await apiV2.savePolicy('p', input).then(() => undefined, (e: unknown) => e);
    expect((error as Error).message).toBe('There is already a policy p');
  });

  test('names the policy that has the priority', async () => {
    server(() => problem(409, 'priority_taken', { policy: 'other' }));
    const error = await apiV2.savePolicy('p', input, { revision: 1 }).then(() => undefined, (e: unknown) => e);
    expect((error as ProblemError).policy).toBe('other');
  });

  test('a deletion has no content', async () => {
    server(() => new Response(null, { status: 204 }));
    expect(await apiV2.deletePolicy('p', { revision: 3 })).toBeUndefined();
    expect(sent[0].headers.get('If-Match')).toBe('"3"');
  });

  test('tells a change by somebody else from other errors', () => {
    expect(isOutdated(new ProblemError('x', 412, 'revision_mismatch'))).toBe(true);
    expect(isOutdated(new ProblemError('x', 404, 'not_found'))).toBe(true);
    expect(isOutdated(new ProblemError('x', 409, 'priority_taken'))).toBe(false);
  });

  test('a server without the endpoint is not one without a database', () => {
    expect(isUnavailable(new ProblemError('x', 501, 'not_implemented'))).toBe(true);
    for (const code of ['database_required', 'encryption_key_required', 'agents_required']) expect(isUnavailable(new ProblemError('x', 501, code))).toBe(false);
    expect(isFinal(new ProblemError('x', 501))).toBe(true);
  });

  test('older servers ignore the phase, so what has a pull request is left out', async () => {
    const w = { cluster: 'a', namespace: 'b', kind: 'Deployment', name: 'c' };
    server(() => Response.json({ items: [{ id: '1', phase: 'proposed' }, { id: '2', state: 'open' }] }));
    expect((await apiV2.listWaitingChanges(w)).map((c) => c.id)).toEqual(['1']);
  });

  test('an older server is asked without the phase, and the phase comes from the state', async () => {
    const answers = [
      { id: 'open', state: 'open' },
      { id: 'closed', state: 'closed' },
      { id: 'merged', state: 'merged' },
      { id: 'live', state: 'merged', rolledOutAt: '2026-12-30T10:00:00Z', verification: { phase: 'Observing' } },
      { id: 'good', state: 'merged', rolledOutAt: '2026-12-30T10:00:00Z', verification: { phase: 'Verified' } },
      { id: 'bad', state: 'merged', rolledOutAt: '2026-12-30T10:00:00Z', verification: { phase: 'Regressed' } },
      { id: 'unclear', state: 'merged', verification: { phase: 'Inconclusive' } },
    ];
    server((request) =>
      new URL(request.url).searchParams.has('phase')
        ? Response.json({ title: 'Bad Request', status: 400, code: 'invalid_parameter', detail: 'There is no parameter "phase" here' }, { status: 400 })
        : Response.json({ items: answers }),
    );
    const phases = async () => (await apiV2.listAllChanges({ clusters: ['a'], phases: ['all'] })).items.map((c) => c.phase);
    expect(await phases()).toEqual(['opened', 'closed', 'merged', 'rolledOut', 'verified', 'regressed', 'inconclusive']);
    await phases();
    expect(sent.map((r) => new URL(r.url).searchParams.getAll('phase'))).toEqual([['all'], [], []]);
    expect(sent.every((r) => new URL(r.url).searchParams.get('cluster') === 'a')).toBe(true);
  });

  test('what the caller may approve is counted by the server, or from the newest ones by an older server', async () => {
    const mine = { id: 'mine', state: 'open', approval: { mayDecide: { approve: true, reject: true } } };
    const own = { id: 'own', state: 'open', approval: { mayDecide: { approve: false, reject: true } } };
    let knows = true;
    server((request) =>
      !new URL(request.url).searchParams.has('mayApprove')
        ? Response.json({ items: [mine, own], total: 2 })
        : knows
          ? Response.json({ items: [mine], total: 73 })
          : Response.json({ title: 'Bad Request', status: 400, code: 'invalid_parameter', detail: 'There is no parameter "mayApprove" here' }, { status: 400 }),
    );
    expect(await apiV2.countMyApprovals(['a'])).toBe(73);
    expect(new URL(sent[0].url).search).toBe('?cluster=a&mayApprove=true&pageSize=1');
    knows = false;
    expect(await apiV2.countMyApprovals([])).toBe(1);
    expect((await apiV2.listMyApprovals([])).map((c) => c.id)).toEqual(['mine']);
    expect(sent.map((r) => new URL(r.url).searchParams.get('approval'))).toEqual([null, null, 'pending', 'pending']);
  });

  test('a phase that the server refuses for another reason stays an error', async () => {
    const now = Date.now;
    Date.now = () => now() + 3_600_000;
    server(() => Response.json({ title: 'Bad Request', status: 400, code: 'invalid_parameter', detail: 'phase must be one of proposed, opened' }, { status: 400 }));
    const error = await apiV2.listAllChanges({ clusters: [], phases: ['all'] }).catch((e: unknown) => e);
    Date.now = now;
    expect(String(error)).toContain('phase must be one of');
    expect(sent).toHaveLength(1);
  });
});
