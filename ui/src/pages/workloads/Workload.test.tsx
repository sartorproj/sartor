import { describe, expect, test } from 'bun:test';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { renderToStaticMarkup } from 'react-dom/server';
import { MemoryRouter, Route, Routes } from 'react-router';
import { AREAS } from '@/areas';
import type { Area, WorkloadTab } from '@/areas/types';
import type { Tailoring } from '@/lib/api';
import { setTailoring, WORKLOAD_ROUTE } from '@/lib/v2/testFixtures';
import Workload from './Workload';

const TAILORING = {
  metadata: { name: 'example-api', namespace: 'apps' },
  spec: { target: { kind: 'Deployment', name: 'example-api' }, fitProfileRef: { name: 'balanced' }, paused: false },
  status: {},
} as unknown as Tailoring;

const area = (over: Partial<Area>): Area => ({ id: 'extra', routes: {}, ...over });
const tabOf = (over: Partial<WorkloadTab> = {}): WorkloadTab => ({ path: 'promotions', label: 'Promotions', load: async () => ({ default: () => null }), ...over });

function page(tab: string, areas: Area[], client = new QueryClient()) {
  const path = setTailoring(client, TAILORING);
  const html = renderToStaticMarkup(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={[path + tab]}>
        <Routes>
          <Route path={WORKLOAD_ROUTE} element={<Workload areas={areas} />} />
        </Routes>
      </MemoryRouter>
    </QueryClientProvider>,
  );
  return html.replace(/<[^>]+>/g, ' ').replace(/&#x27;/g, "'").replace(/\s+/g, ' ');
}

describe('what other areas add to the page of a workload', () => {
  test('nothing is needed from them', () => {
    const t = page('', []);
    expect(t).toMatch(/Timeline Sizing Usage Scaling Settings/);
    expect(t).toContain('Events');
  });

  test('a tab, before the settings', () => {
    const areas = [area({ workloadTabs: [tabOf()] })];
    expect(page('', areas)).toMatch(/Scaling Promotions Settings/);
    expect(page('/promotions', areas)).toContain('Loading Promotions');
  });

  test('a tab that the server is too old for is no tab, and its address says so', () => {
    const areas = [area({ workloadTabs: [tabOf({ shown: () => false })] })];
    expect(page('', areas)).not.toContain('Promotions');
    expect(page('/promotions', areas)).toContain("Promotions isn't available here");
    expect(page('/nothing', areas)).toContain('This page has no such tab');
  });

  test('rows of the timeline: left out, with what is missing, and while they load', () => {
    const load = async () => ({ events: [] });
    const t = page('', [area({ timeline: [{ id: 'a', label: 'Too new', shown: () => false, load }, { id: 'b', label: 'Mesh', missing: () => 'No service mesh is connected', load }, { id: 'c', label: 'Alerts', load }] })]);
    expect(t).not.toContain('Too new');
    expect(t).toMatch(/Mesh No service mesh is connected Alerts Loading… Sartor/);
  });
});

test('no area uses the address of a tab that is there already, or that of another one', () => {
  const paths = ['sizing', 'usage', 'scaling', 'settings', ...AREAS.flatMap((a) => a.workloadTabs ?? []).map((t) => t.path)];
  expect(new Set(paths).size).toBe(paths.length);
  const rows = ['sartor', 'scaling', 'pods', 'all', ...AREAS.flatMap((a) => a.timeline ?? []).map((s) => s.id)];
  expect(new Set(rows).size).toBe(rows.length);
});
