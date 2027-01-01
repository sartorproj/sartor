import { expect, test } from 'bun:test';
import { renderToStaticMarkup } from 'react-dom/server';
import { MemoryRouter } from 'react-router';
import type { StartStep } from './startSteps';
import { StartSteps } from './StepList';

const step = (id: StartStep['id'], over: Partial<StartStep>): StartStep => ({ id, title: id, state: 'later', text: 'x', ...over });
const html = (steps: StartStep[]) => renderToStaticMarkup(<MemoryRouter><StartSteps steps={steps} /></MemoryRouter>);
const primary = /bg-primary[^>]*>(?:<a[^>]*>)?([^<]*)/g;

test('only the step that is next has a main button, and its commands are open', () => {
  const out = html([
    step('metrics', { state: 'done' }),
    step('workloads', { state: 'next', link: { to: '/new-policy', label: 'Choose workloads' } }),
    step('git', { run: { label: 'Turn on', commands: ['helm upgrade'] } }),
    step('clusters', { link: { to: '/new-cluster', label: 'Add a cluster' } }),
  ]);
  expect([...out.matchAll(primary)].map((m) => m[1])).toEqual(['Choose workloads']);
  expect(out).not.toContain('<details open');
  expect([...renderToStaticMarkup(<MemoryRouter><StartSteps main={false} steps={[step('workloads', { state: 'next', link: { to: '/new-policy', label: 'Choose workloads' } })]} /></MemoryRouter>).matchAll(primary)]).toEqual([]);
  expect(html([step('metrics', { state: 'next', run: { label: 'Set it', commands: ['helm upgrade'] } })])).toContain('<details open');
});
