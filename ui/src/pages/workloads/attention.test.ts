import { afterEach, expect, test } from 'bun:test';
import { workload } from '@/lib/v2/testFixtures';
import { pullRequestAttention, pullRequestItems, workloadAttention } from './attention';
import { matchingPlaces, placesOf } from './followedRows';

const { fetch } = globalThis;
afterEach(() => {
  globalThis.fetch = fetch;
});

test('open pull requests with a warning, in the picked clusters', async () => {
  const ref = { cluster: 'example-east', namespace: 'apps', kind: 'Deployment' };
  const pullRequest = (over: object) => ({ provider: 'gitlab', number: 7, state: 'open', ...over });
  const items = [
    workload({ ...ref, name: 'risky', pullRequest: pullRequest({ warning: ' Check it: <b>too low</b>. ' }) }),
    workload({ ...ref, name: 'fine', pullRequest: pullRequest({}) }),
    workload({ ...ref, name: 'blank', pullRequest: pullRequest({ warning: ' ' }) }),
    workload({ ...ref, name: 'none', pullRequest: undefined }),
  ];
  const asked: string[] = [];
  globalThis.fetch = (async (input: Request | URL | string) => {
    asked.push(input instanceof Request ? input.url : String(input));
    return Response.json({ items, total: items.length, totals: {} });
  }) as unknown as typeof fetch;
  // Both sources of Home ask at the same time, and the list is read once.
  const [found] = await Promise.all([pullRequestAttention.load(['example-east']), workloadAttention.load(['example-east'])]);
  expect(found).toEqual([
    {
      id: expect.any(String),
      title: 'risky has an open pull request to check, MR !7',
      text: 'example-east, apps. Check it: <b>too low</b>.',
      tone: 'warn',
      action: { label: 'Open the workload', to: '/clusters/example-east/namespaces/apps/workloads/Deployment/risky' },
    },
  ]);
  expect(asked).toHaveLength(1);
  expect(asked[0]).toContain('cluster=example-east');
});

test('many are one line that leads to them', () => {
  const risky = Array.from({ length: 40 }, (_, i) => workload({ name: `example-${i}`, pullRequest: { provider: 'github', number: i, state: 'open', warning: 'Check it' } as never }));
  expect(pullRequestItems(risky)).toMatchObject([{ title: '40 open pull requests need a check before merging', text: 'Their values may be too low: example-0, example-1, example-2, and 37 more.', action: { to: '/workloads?change=check' } }]);
  expect(matchingPlaces(placesOf([...risky, workload({ name: 'fine', pullRequest: { provider: 'github', number: 1, state: 'open' } as never })]), { search: '', filters: { change: 'check' } })).toHaveLength(40);
});
